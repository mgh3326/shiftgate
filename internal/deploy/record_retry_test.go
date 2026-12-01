package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

// R1: an intent opened after the pass started still owns its queued record.
func TestRetryContainerSkipsIntentOpenedDuringPass(t *testing.T) {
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
	for name, payload := range map[string]string{"aaaa.json": `{"source":"first"}`, "bbbb.json": `{"source":"late"}`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	timeout := config.Duration(time.Second)
	g := &Gate{
		Cfg:   &config.File{Record: &config.Record{Command: []string{hook, output}, Timeout: &timeout}, Services: []*config.Service{{Name: "web"}}},
		Store: state.Store{Dir: root},
	}
	// A new operation opens its intent right after the first record is
	// delivered: after any snapshot taken at the start of the pass.
	g.recordFileRemove = func(path string) error {
		if err := g.Store.Save(&state.State{Service: "web", Pending: &state.Intent{OpID: "bbbb"}}); err != nil {
			t.Fatal(err)
		}
		return removeSyncedFile(path)
	}
	g.retryServiceRecords(context.Background(), &config.Service{Name: "web"})
	delivered, err := os.ReadFile(output)
	if err != nil || string(delivered) != "{\"source\":\"first\"}\n" {
		t.Fatalf("retry delivered %q, %v; want only the first payload", delivered, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "bbbb.json")); err != nil {
		t.Fatalf("record of the intent opened mid-pass was removed: %v", err)
	}
}

// R2: the hook runs with the service lock free; only a successful hook removes the file.
func TestRetryContainerDeliversOutsideServiceLockAndKeepsFailures(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "web", "records")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	started, release := filepath.Join(root, "started"), filepath.Join(root, "release")
	hook := filepath.Join(root, "hook")
	script := "#!/bin/sh\npayload=$(cat)\n: > \"$1\"\nwhile [ ! -e \"$2\" ]; do sleep 0.01; done\n[ \"$payload\" != '{\"source\":\"bad\"}' ]\n"
	if err := os.WriteFile(hook, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, payload := range map[string]string{"aaaa.json": `{"source":"ok"}`, "bbbb.json": `{"source":"bad"}`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	timeout := config.Duration(5 * time.Second)
	g := &Gate{
		Cfg:   &config.File{Record: &config.Record{Command: []string{hook, started, release}, Timeout: &timeout}, Services: []*config.Service{{Name: "web"}}},
		Store: state.Store{Dir: root},
	}
	lockErr := make(chan error, 1)
	go func() {
		for {
			if _, err := os.Stat(started); err == nil {
				break
			}
			time.Sleep(time.Millisecond)
		}
		lock, err := g.Store.LockService("web")
		if err == nil {
			err = lock.Unlock()
		}
		lockErr <- err
		_ = os.WriteFile(release, nil, 0o600)
	}()
	g.retryServiceRecords(context.Background(), &config.Service{Name: "web"})
	if err := <-lockErr; err != nil {
		t.Fatalf("service lock was held while the hook ran: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "aaaa.json")); !os.IsNotExist(err) {
		t.Fatalf("delivered record remains: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "bbbb.json")); err != nil {
		t.Fatalf("record whose hook failed was removed: %v", err)
	}
}

// R5: a batch retried without a host lock holds one lock across its records.
func TestRetryBinaryRecordsTakeHostLockOncePerBatch(t *testing.T) {
	f := newReleaseFixture(t)
	dir := f.gate.recordDir("tool")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	const batch = 4
	for i := 0; i < batch; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("op%d.json", i)), []byte(`{"n":1}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r, lock, err := f.gate.beginBinary("tool")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	// Spin on the host lock for the whole retry. Each time it is free, count
	// how many records were delivered: a value inside the batch is a gap
	// between two records, where a per-record lock would have been released.
	hostPath := filepath.Join(f.gate.Store.Dir, "host.lock")
	stop, done := make(chan struct{}), make(chan int)
	go func() {
		gaps := 0
		for {
			select {
			case <-stop:
				done <- gaps
				return
			default:
			}
			h, err := os.OpenFile(hostPath, os.O_RDWR|os.O_CREATE, 0o600)
			if err != nil {
				continue
			}
			if syscall.Flock(int(h.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
				sent, _ := os.ReadFile(f.records)
				if n := strings.Count(string(sent), "\n"); n > 0 && n < batch {
					gaps++
				}
			}
			h.Close()
		}
	}()
	r.retryRecords(t.Context(), "tool", "", r)
	close(stop)
	if gaps := <-done; gaps != 0 {
		t.Fatalf("host lock was released between records of one batch (%d gaps)", gaps)
	}
	if n := strings.Count(f.read(f.records), "\n"); n != batch {
		t.Fatalf("delivered %d records, want %d", n, batch)
	}
	if r.host != nil {
		t.Fatal("batch host lock leaked into the run")
	}
	if h, err := f.gate.Store.LockHost(true, 0); err != nil {
		t.Fatalf("host lock still held after the batch: %v", err)
	} else {
		h.Unlock()
	}
}
