package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mgh3326/shiftgate/internal/config"
	"github.com/mgh3326/shiftgate/internal/state"
)

func TestRetryContainerRecordSyncsSuccessfulRemoval(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queued.json")
	if err := os.WriteFile(path, []byte(`{"source":"queued"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	timeout := config.Duration(time.Second)
	removed := false
	g := &Gate{
		Cfg: &config.File{Record: &config.Record{Command: []string{"/bin/cat"}, Timeout: &timeout}},
		recordFileRemove: func(path string) error {
			removed = true
			return removeSyncedFile(path)
		},
	}
	if err := g.retryContainerRecord(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	if !removed {
		t.Fatal("accepted container record removal did not sync its directory")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("accepted record remains: %v", err)
	}
}

func TestRetryContainerSkipsEveryHashForOpenIntent(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "web", "records")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(root, "delivered")
	hook := filepath.Join(root, "capture")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ncat >> \"$1\"\nprintf '\\n' >> \"$1\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"open.11111111.json":  `{"source":"open one"}`,
		"open.22222222.json":  `{"source":"open two"}`,
		"older.33333333.json": `{"source":"older"}`,
	}
	for name, payload := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	timeout := config.Duration(time.Second)
	g := &Gate{
		Cfg:   &config.File{Record: &config.Record{Command: []string{hook, output}, Timeout: &timeout}, Services: []*config.Service{{Name: "web"}}},
		Store: state.Store{Dir: root},
	}
	if err := g.Store.Save(&state.State{Service: "web", Pending: &state.Intent{OpID: "open"}}); err != nil {
		t.Fatal(err)
	}
	g.retryServiceRecords(context.Background(), &config.Service{Name: "web"})
	delivered, err := os.ReadFile(output)
	if err != nil || string(delivered) != fmt.Sprint(files["older.33333333.json"], "\n") {
		t.Fatalf("retry delivered %q, %v; want only the other op payload", delivered, err)
	}
	for _, name := range []string{"open.11111111.json", "open.22222222.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("open intent payload %s was not skipped: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "older.33333333.json")); !os.IsNotExist(err) {
		t.Fatalf("other op payload was not removed after delivery: %v", err)
	}
}

func TestDeliverRecordReusesIdenticalLegacyPayload(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "tool", "records")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"source":"queued"}`)
	legacy := filepath.Join(dir, "open.json")
	if err := os.WriteFile(legacy, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	timeout := config.Duration(time.Second)
	g := &Gate{
		Cfg:   &config.File{Record: &config.Record{Command: []string{"/bin/cat"}, Timeout: &timeout}},
		Store: state.Store{Dir: root},
	}
	if err := g.deliverOrKeepRecord(context.Background(), "tool", "open", payload); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("identical legacy payload remains after delivery: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("record files after delivery = %v, %v", entries, err)
	}
}

func TestRecordPathFallsBackToFullDigestOnShortCollision(t *testing.T) {
	dir := t.TempDir()
	const opID = "same-op"
	payload := []byte(`{"source":"new payload"}`)
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	short := filepath.Join(dir, opID+"."+digest[:8]+".json")
	if err := os.WriteFile(short, []byte(`{"source":"different payload"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	path, err := recordPath(dir, opID, payload)
	want := filepath.Join(dir, opID+"."+digest+".json")
	if err != nil || path != want {
		t.Fatalf("record path = %q, %v; want collision-safe path %q", path, err, want)
	}
	if !isPendingRecord(filepath.Base(path), opID) {
		t.Fatalf("retry does not recognize collision-safe filename %q as op %s", filepath.Base(path), opID)
	}
}
