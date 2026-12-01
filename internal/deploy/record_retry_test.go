package deploy

import (
	"context"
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
	g.retryContainerRecords(context.Background(), "web", "open")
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
