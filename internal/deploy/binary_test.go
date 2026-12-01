package deploy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mgh3326/shiftgate/internal/config"
	"github.com/mgh3326/shiftgate/internal/state"
)

const testCommit = "2345678901234567890123456789012345678901"

type releaseFixture struct {
	t       *testing.T
	gate    *Gate
	path    string
	records string
	ready   string
	run     string

	latest, status string
	assets         map[string]string
	sums           map[string]string
	headGate       func()
	requests       atomic.Int32
	api, sum, dl   atomic.Int32
}

func newReleaseFixture(t *testing.T) *releaseFixture {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	f := &releaseFixture{
		t: t, path: filepath.Join(dir, "tool"), records: filepath.Join(dir, "sent"),
		ready: filepath.Join(dir, "record-ready"), run: filepath.Join(dir, "record"),
		latest: "v1.1.0", status: "success", assets: map[string]string{}, sums: map[string]string{},
	}
	f.release("v1.1.0", binaryScript("v1.1.0"))
	f.release("v1.0.0", binaryScript("v1.0.0"))
	f.write(f.run, "#!/bin/sh\n[ -f \"$1\" ] || exit 17\ncat >> \"$2\"\nprintf '\\n' >> \"$2\"\n", 0o700)
	f.write(f.ready, "", 0o600)
	cfg, err := config.Parse([]byte(fmt.Sprintf(`
state_dir: %q
record:
  command: [%q, %q, %q]
  target: sandbox
binaries:
  - name: tool
    github: owner/repo
    asset: tool_{tag}
    require_status: [deploy-ok]
    version: ["{candidate}", "--version"]
    layout: {file: %q}
    keep: 1
`, filepath.Join(dir, "state"), f.run, f.ready, f.records, f.path)))
	if err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(http.HandlerFunc(f.serveWeb))
	t.Cleanup(web.Close)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		f.api.Add(1)
		tag, ok := strings.CutPrefix(r.URL.Path, "/repos/owner/repo/commits/")
		if r.Method != http.MethodGet || !ok || !strings.HasSuffix(tag, "/status") ||
			!config.ValidReleaseTag(strings.TrimSuffix(tag, "/status")) {
			t.Errorf("unexpected status request %s %s", r.Method, r.URL)
		}
		fmt.Fprintf(w, `{"sha":%q,"statuses":[{"context":"deploy-ok","state":%q}]}`, testCommit, f.status)
	}))
	t.Cleanup(api.Close)
	f.gate = &Gate{Cfg: cfg, Store: state.Store{Dir: cfg.StateDir}, GitHubWebBaseURL: web.URL, GitHubBaseURL: api.URL}
	return f
}

func (f *releaseFixture) serveWeb(w http.ResponseWriter, r *http.Request) {
	f.requests.Add(1)
	switch {
	case r.URL.Path == "/owner/repo/releases/latest" && r.Method == http.MethodHead:
		if f.headGate != nil {
			f.headGate()
		}
		w.Header().Set("Location", "/owner/repo/releases/tag/"+f.latest)
		w.WriteHeader(http.StatusFound)
	case strings.HasPrefix(r.URL.Path, "/owner/repo/releases/download/") && r.Method == http.MethodGet:
		tag, asset, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/owner/repo/releases/download/"), "/")
		switch asset {
		case "SHA256SUMS":
			f.sum.Add(1)
			fmt.Fprint(w, f.sums[tag])
		case "tool_" + tag:
			f.dl.Add(1)
			fmt.Fprint(w, f.assets[tag])
		default:
			f.t.Errorf("unexpected asset request: %s", r.URL)
			http.NotFound(w, r)
		}
	default:
		f.t.Errorf("unexpected web request: %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}
}

func binaryScript(tag string) string {
	return "#!/bin/sh\nprintf '%s\\n' '" + tag + "'\n"
}

func testSum(data string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(data))) }

func (f *releaseFixture) release(tag, data string) {
	f.assets[tag] = data
	f.sums[tag] = testSum(data) + " *tool_" + tag + "\n"
}

func (f *releaseFixture) write(path, content string, mode os.FileMode) {
	f.t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		f.t.Fatal(err)
	}
}

func (f *releaseFixture) keptPath(tag string) string {
	return keptBinaryPath(f.path, tag, testSum(f.assets[tag]))
}

func (f *releaseFixture) previousRef(tag string) string {
	return "local:" + filepath.Base(f.keptPath(tag)) + "@sha256:" + testSum(f.assets[tag])
}

func (f *releaseFixture) old() {
	f.t.Helper()
	f.write(f.path, f.assets["v1.0.0"], 0o751)
	if err := os.Chmod(f.path, 0o751); err != nil {
		f.t.Fatal(err)
	}
}

func (f *releaseFixture) follow(wantCode int, action, reason string) {
	f.t.Helper()
	got, err := f.gate.FollowBinary(f.t.Context(), "tool")
	if ExitCode(err) != wantCode || (wantCode == 0 && (got == nil || got.Action != action || got.Reason != reason)) {
		f.t.Fatalf("follow = %+v, %v (exit %d), want %d %s %q", got, err, ExitCode(err), wantCode, action, reason)
	}
}

func (f *releaseFixture) state() *state.BinaryState {
	f.t.Helper()
	s, err := f.gate.Store.LoadBinary("tool")
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *releaseFixture) read(path string) string {
	f.t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(data)
}

func (f *releaseFixture) assertInstalled(tag string) {
	f.t.Helper()
	s := f.state()
	if s.Kind != "binary" || s.InstalledTag != tag || s.InstalledSHA256 != testSum(f.assets[tag]) || s.Pending != nil {
		f.t.Fatalf("unexpected state: %+v", s)
	}
	if actual := f.read(f.path); actual != f.assets[tag] {
		f.t.Fatalf("installed bytes = %q, want %q", actual, f.assets[tag])
	}
}

func (f *releaseFixture) recordLines() []string {
	f.t.Helper()
	return strings.Split(strings.TrimSuffix(f.read(f.records), "\n"), "\n")
}

func (f *releaseFixture) assertRecord(line, outcome, tag string, previous any) {
	f.t.Helper()
	var record map[string]any
	if err := json.Unmarshal([]byte(line), &record); err != nil {
		f.t.Fatal(err)
	}
	if len(record) != 15 || record["schema"] != "deploy-record/v0" || record["result"] != outcome ||
		record["service"] != "tool" || record["target"] != "sandbox" || record["release"] != tag ||
		record["deployed_ref"] != "tool_"+tag+"@sha256:"+testSum(f.assets[tag]) || record["previous_ref"] != previous ||
		record["head_sha"] != testCommit {
		f.t.Fatalf("unexpected deploy record: %s", line)
	}
}

func TestBinaryAdoptAndFollow(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	original, err := os.Stat(f.path)
	if err != nil {
		t.Fatal(err)
	}
	f.follow(0, FollowDeployed, "")
	f.assertInstalled("v1.1.0")
	backup := f.keptPath("v1.0.0")
	if f.read(backup) != f.assets["v1.0.0"] {
		t.Fatal("kept file differs from the original")
	}
	info, err := os.Stat(backup)
	if err != nil || info.Mode().Perm() != 0o751 {
		t.Fatalf("kept file stat = %v, %v", info, err)
	}
	a, b := original.Sys().(*syscall.Stat_t), info.Sys().(*syscall.Stat_t)
	if a.Uid != b.Uid || a.Gid != b.Gid || os.SameFile(original, info) {
		t.Fatalf("backup must be a copy with the original owner: installed=%v kept=%v", a, b)
	}
	s := f.state()
	if s.InstalledAsset == nil || *s.InstalledAsset != "tool_v1.1.0" || s.InstalledCommit == nil ||
		*s.InstalledCommit != testCommit || len(s.Kept) != 1 || s.Kept[0].Asset != nil || s.Kept[0].Commit != nil {
		t.Fatalf("unexpected installed and adopted metadata: %+v", s)
	}
	lines := f.recordLines()
	if len(lines) != 1 {
		t.Fatalf("expected one record, got %q", lines)
	}
	f.assertRecord(lines[0], "success", "v1.1.0", f.previousRef("v1.0.0"))
	if f.api.Load() != 1 || f.sum.Load() != 1 || f.dl.Load() != 1 {
		t.Fatalf("expected one status, checksum and asset request, got %d %d %d", f.api.Load(), f.sum.Load(), f.dl.Load())
	}
	for _, tag := range []string{"v1.1.0", "v1.0.0"} {
		f.latest = tag
		f.follow(0, FollowUpToDate, "")
	}
	if f.api.Load() != 1 || f.sum.Load() != 1 || f.dl.Load() != 1 || len(f.recordLines()) != 1 {
		t.Fatal("equal and older latest tags must skip the API, downloads and record")
	}
}

func TestBinaryUnparseableAdoption(t *testing.T) {
	f := newReleaseFixture(t)
	f.write(f.path, binaryScript("development"), 0o700)
	_, err := f.gate.FollowBinary(t.Context(), "tool")
	if ExitCode(err) != 1 || !strings.Contains(err.Error(), "cannot identify the installed version of "+f.path) {
		t.Fatalf("adoption failure: %v", err)
	}
	if _, err := os.Stat(f.gate.Store.Path("tool")); !os.IsNotExist(err) || f.requests.Load() != 0 {
		t.Fatalf("unparseable adoption wrote state or requested GitHub: stat=%v requests=%d", err, f.requests.Load())
	}
}

func TestBinaryRecordOptOut(t *testing.T) {
	f := newReleaseFixture(t)
	f.gate.Cfg.Binaries[0].Record = true
	f.follow(0, FollowDeployed, "")
	if _, err := os.Stat(f.records); !os.IsNotExist(err) {
		t.Fatalf("opted-out binary called the record hook: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.gate.Store.Dir, "tool", "records")); !os.IsNotExist(err) {
		t.Fatalf("opted-out binary kept a record: %v", err)
	}
}

func TestBinaryCandidateWaiting(t *testing.T) {
	f := newReleaseFixture(t)
	for _, tag := range []string{"invalid", "%"} {
		f.latest = tag
		f.follow(0, FollowWaiting, "bad_latest")
	}
	if f.requests.Load() != 2 {
		t.Fatalf("unexpected requests for bad latest: %d", f.requests.Load())
	}
	f.latest = "v1.1.0"
	sums := f.sums[f.latest]
	f.sums[f.latest] = testSum("other") + "  other_asset\n"
	f.follow(0, FollowWaiting, "no_asset")
	if f.api.Load() != 0 || f.dl.Load() != 0 {
		t.Fatal("a missing asset should skip the API and asset download")
	}
	f.sums[f.latest] = sums
	f.status = "pending"
	now := time.Now()
	f.gate.Now = func() time.Time { return now }
	f.follow(0, FollowWaiting, "status_pending:deploy-ok")
	f.follow(0, FollowWaiting, "status_pending:deploy-ok")
	if f.api.Load() != 1 || f.dl.Load() != 0 || f.state().Gate.Tag != f.latest {
		t.Fatal("status was not cached")
	}
	now = now.Add(5 * time.Minute)
	f.status = "success"
	f.follow(0, FollowDeployed, "")
	f.assertInstalled("v1.1.0")
	if f.api.Load() != 2 || f.state().Gate != nil {
		t.Fatal("expired gate was not rechecked and cleared")
	}
}

func TestBinaryFailures(t *testing.T) {
	for _, tc := range []struct{ name, hold, step string }{
		{name: "checksum", step: "3"},
		{name: "version", hold: "bad_version", step: "4"},
		{name: "stage", step: "7"},
		{name: "final_version", hold: "start_failed", step: "8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			switch tc.name {
			case "checksum":
				f.sums[f.latest] = testSum("wrong") + "  tool_" + f.latest + "\n"
			case "version":
				f.release(f.latest, binaryScript("v9.9.9"))
			case "stage":
				f.write(f.keptPath("v1.0.0"), "foreign staging file", 0o600)
			case "final_version":
				f.release(f.latest, "#!/bin/sh\ncase \"$0\" in */tool) exit 5;; esac\necho v1.1.0\n")
			}
			f.follow(1, "", "")
			f.assertInstalled("v1.0.0")
			s := f.state()
			if tc.hold == "" && s.Hold != nil {
				t.Fatalf("unexpected hold: %+v", s.Hold)
			}
			if tc.name == "checksum" {
				if _, err := os.Stat(f.records); !os.IsNotExist(err) {
					t.Fatalf("step 3 must not record: %v", err)
				}
			} else {
				if tc.hold != "" && (s.Hold == nil || s.Hold.Tag != f.latest || s.Hold.Reason != tc.hold) {
					t.Fatalf("hold = %+v, want %s", s.Hold, tc.hold)
				}
				lines := f.recordLines()
				if len(lines) != 1 {
					t.Fatalf("want one failure record, got %q", lines)
				}
				f.assertRecord(lines[0], "failure", f.latest, f.previousRef("v1.0.0"))
				if !strings.Contains(lines[0], `"failed_step":"`+tc.step+`"`) {
					t.Fatalf("wrong failure step: %s", lines[0])
				}
			}
			if tc.name == "stage" && f.read(f.keptPath("v1.0.0")) != "foreign staging file" {
				t.Fatal("stage failure removed a target it didn't create")
			}
			path := filepath.Join(f.gate.Store.Dir, "tool", "dl", f.latest, "tool_"+f.latest)
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("download remains after failure: %v", err)
			}
		})
	}
}

func TestBinaryRecover(t *testing.T) {
	for _, tc := range []struct {
		point binaryCheckpoint
		tag   string
		hold  string
		code  int
	}{
		{checkpointStaging, "v1.0.0", "interrupted", 1},
		{checkpointStarting, "v1.0.0", "interrupted", 1},
		{checkpointSwitched, "v1.0.0", "start_failed", 1},
		{checkpointFinalizing, "v1.1.0", "", 0},
	} {
		t.Run(string(tc.point), func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			f.gate.binaryCheckpoint = func(got binaryCheckpoint) {
				if got == tc.point {
					panic(tc.point)
				}
			}
			func() {
				defer func() {
					if got := recover(); got != tc.point {
						t.Fatalf("did not crash at %s: %v", tc.point, got)
					}
				}()
				f.gate.FollowBinary(t.Context(), "tool")
			}()
			f.gate.binaryCheckpoint = nil
			download := filepath.Join(f.gate.Store.Dir, "tool", "dl", f.latest, "tool_"+f.latest)
			if _, err := os.Stat(download); err != nil {
				t.Fatalf("crashed attempt must leave its download for recovery: %v", err)
			}
			before := f.requests.Load()
			f.follow(3, "", "")
			pending := f.state().Pending
			if pending == nil {
				t.Fatal("missing recovery intent")
			}
			if _, err := f.gate.RecoverBinary(t.Context(), "tool"); ExitCode(err) != tc.code {
				t.Fatalf("recover = %v (exit %d), want %d", err, ExitCode(err), tc.code)
			}
			f.assertInstalled(tc.tag)
			s := f.state()
			if (tc.hold != "" && (s.Hold == nil || s.Hold.Reason != tc.hold)) || (tc.hold == "" && s.Hold != nil) {
				t.Fatalf("unexpected hold: %+v", s.Hold)
			}
			paths := []string{f.path + ".new", download}
			if pending.Staged != nil {
				paths = append(paths, pending.Staged.Path)
			}
			for _, path := range paths {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("file %s remains: %v", path, err)
				}
			}
			lines := f.recordLines()
			if len(lines) != 1 {
				t.Fatalf("want one record, got %q", lines)
			}
			if tc.code == 0 && lines[0] != string(pending.Record) {
				t.Fatalf("replayed bytes differ: %q vs %q", lines[0], pending.Record)
			}
			statePath := f.gate.Store.Path("tool")
			committed := f.read(statePath)
			if res, err := f.gate.RecoverBinary(t.Context(), "tool"); err != nil || res.Action != "idle" {
				t.Fatalf("second recover = %+v, %v", res, err)
			}
			if f.read(statePath) != committed || len(f.recordLines()) != 1 || f.requests.Load() != before {
				t.Fatal("recover replay changed state, sent a record again, or contacted GitHub")
			}
		})
	}
}

func TestBinaryRecordRetry(t *testing.T) {
	f := newReleaseFixture(t)
	if err := os.Remove(f.ready); err != nil {
		t.Fatal(err)
	}
	f.follow(0, FollowDeployed, "")
	f.assertInstalled(f.latest)
	path := filepath.Join(f.gate.recordDir("tool"), f.state().LastOp.OpID+".json")
	saved := f.read(path)
	f.assertRecord(saved, "success", f.latest, nil)
	f.write(f.ready, "", 0o600)
	f.follow(0, FollowUpToDate, "")
	if lines := f.recordLines(); len(lines) != 1 || lines[0] != saved {
		t.Fatalf("retry changed payload or delivered multiple times: %q", lines)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("accepted record was not deleted: %v", err)
	}
}

func TestBinaryRecordWaitDelayKillsBackgroundReader(t *testing.T) {
	f := newReleaseFixture(t)
	f.write(f.run, `#!/bin/sh
set -eu
exec 5<&0
/bin/sleep 30 <&5 >/dev/null 2>&1 &
printf '%s\n' "$!" > "$1"
`, 0o700)
	lock, err := f.gate.Store.LockService("tool")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	timeout := config.Duration(14 * time.Second)
	f.gate.Cfg.Record.Timeout = &timeout
	err = runRecordCommand(t.Context(), f.gate.Cfg.Record, bytes.Repeat([]byte("x"), 8<<20), lock.File())
	var pid int
	if _, readErr := fmt.Sscanf(f.read(f.ready), "%d", &pid); readErr != nil || pid <= 0 {
		t.Fatalf("invalid recorder helper PID: %q (%v)", f.read(f.ready), readErr)
	}
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("record result = %v, want stdin wait failure", err)
	}
	assertBinaryRecordHelperGone(t, pid)
}

func assertBinaryRecordHelperGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("record helper %d still running after hook returned", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestBinaryRecordPreservesBackgroundSenderAfterSuccess(t *testing.T) {
	f := newReleaseFixture(t)
	f.write(f.run, `#!/bin/sh
set -eu
cat > "$2.pending"
(
    i=0
    while [ ! -f "$1.send" ] && [ "$i" -lt 200 ]; do
        /bin/sleep 0.05
        i=$((i+1))
    done
    [ ! -f "$1.send" ] || mv "$2.pending" "$2"
) </dev/null >/dev/null 2>&1 &
printf '%s\n' "$!" > "$1"
`, 0o700)
	f.follow(0, FollowDeployed, "")
	var pid int
	if _, err := fmt.Sscanf(f.read(f.ready), "%d", &pid); err != nil || pid <= 0 {
		t.Fatalf("invalid record child PID: %q (%v)", f.read(f.ready), err)
	}
	sent := false
	t.Cleanup(func() {
		if !sent {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("successful record killed the background sender: %v", err)
	}
	if lock, err := f.gate.Store.LockService("tool"); !errors.Is(err, state.ErrLocked) {
		if lock != nil {
			_ = lock.Unlock()
		}
		t.Errorf("service lock with live background sender = %v, want held", err)
	}
	if lock, err := f.gate.Store.LockHost(true, time.Millisecond); !errors.Is(err, state.ErrLocked) {
		if lock != nil {
			_ = lock.Unlock()
		}
		t.Errorf("host lock with live background sender = %v, want held", err)
	}

	f.write(f.ready+".send", "", 0o600)
	deadline := time.Now().Add(3 * time.Second)
	for {
		lock, err := f.gate.Store.LockService("tool")
		if err == nil {
			defer lock.Unlock()
			sent = true
			break
		}
		if !errors.Is(err, state.ErrLocked) || time.Now().After(deadline) {
			t.Fatalf("service lock did not clear after sending the record: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	host, err := f.gate.Store.LockHost(true, time.Millisecond)
	if err != nil {
		t.Fatalf("host lock after sending the record: %v", err)
	}
	defer host.Unlock()
	f.assertRecord(f.read(f.records), "success", f.latest, nil)
}

func TestBinaryManualHold(t *testing.T) {
	f := newReleaseFixture(t)
	if err := f.gate.Hold(t.Context(), "tool", "maintenance"); err != nil {
		t.Fatal(err)
	}
	f.follow(0, FollowHeld, "manual: maintenance")
	if f.requests.Load() != 0 || f.state().ManualHold == nil {
		t.Fatal("manual hold did not stop follow before GitHub")
	}
	f.old()
	if err := f.gate.Unhold(t.Context(), "tool"); err != nil {
		t.Fatal(err)
	}
	f.follow(0, FollowDeployed, "")
	f.assertInstalled(f.latest)
	if st := f.state(); st.ManualHold != nil || len(st.Kept) != 1 || st.Kept[0].Tag != "v1.0.0" {
		t.Fatalf("unhold or adoption after hold failed: %+v", st)
	}
}

func TestBinaryExplicitDeployAndRollback(t *testing.T) {
	f := newReleaseFixture(t)
	f.follow(0, FollowDeployed, "")
	s := f.state()
	s.Hold = &state.BinaryHold{Tag: "v1.0.0", Reason: "bad_version"}
	if err := f.gate.Store.SaveBinary("tool", s); err != nil {
		t.Fatal(err)
	}
	res, err := f.gate.DeployBinary(t.Context(), "tool", "v1.0.0")
	if err != nil || res.Action != FollowDeployed || f.state().Hold != nil {
		t.Fatalf("explicit deployment = %+v, %v; hold=%+v", res, err, f.state().Hold)
	}
	f.assertInstalled("v1.0.0")
	oldRef := "tool_v1.1.0@sha256:" + testSum(f.assets["v1.1.0"])
	f.assertRecord(f.recordLines()[1], "success", "v1.0.0", oldRef)
	before := f.requests.Load()
	res, err = f.gate.RollbackBinary(t.Context(), "tool")
	if err != nil || res.Action != FollowDeployed || res.Tag != "v1.1.0" {
		t.Fatalf("rollback = %+v, %v", res, err)
	}
	f.assertInstalled("v1.1.0")
	s = f.state()
	if s.Hold == nil || s.Hold.Tag != "v1.0.0" || s.Hold.Reason != "rolled_back" ||
		f.requests.Load() != before || len(s.Kept) != 1 || s.Kept[0].Tag != "v1.0.0" {
		t.Fatalf("unexpected rollback state or requests: %+v, %d", s, f.requests.Load()-before)
	}
	if _, err := os.Stat(f.keptPath("v1.1.0")); !os.IsNotExist(err) {
		t.Fatalf("now-active backup was not pruned: %v", err)
	}
	f.assertRecord(f.recordLines()[2], "success", "v1.1.0", "tool_v1.0.0@sha256:"+testSum(f.assets["v1.0.0"]))
}

func TestBinaryServiceLock(t *testing.T) {
	f := newReleaseFixture(t)
	entered, resume := make(chan struct{}), make(chan struct{})
	f.headGate = func() {
		close(entered)
		<-resume
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.gate.FollowBinary(context.Background(), "tool")
		done <- err
	}()
	defer func() {
		close(resume)
		if err := <-done; err != nil {
			t.Errorf("first follow: %v", err)
		}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("first follow never reached GitHub")
	}
	f.follow(75, "", "")
	if f.requests.Load() != 1 {
		t.Fatalf("contending follow made a request: %d", f.requests.Load())
	}
}

func TestBinaryPrunesOldestKeptCopy(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	f.follow(0, FollowDeployed, "")
	f.latest = "v1.2.0"
	f.release(f.latest, binaryScript(f.latest))
	f.follow(0, FollowDeployed, "")
	f.assertInstalled(f.latest)
	if s := f.state(); len(s.Kept) != 1 || s.Kept[0].Tag != "v1.1.0" || f.read(s.Kept[0].Path) != f.assets["v1.1.0"] {
		t.Fatalf("wrong kept files: %+v", s.Kept)
	}
	if _, err := os.Stat(f.keptPath("v1.0.0")); !os.IsNotExist(err) {
		t.Fatalf("oldest kept file still exists: %v", err)
	}
}

func TestBinaryHostLockCoversStageAndFinalize(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	lock, err := f.gate.Store.LockHost(false, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.gate.HostLockWait = time.Millisecond
	f.follow(75, "", "")
	f.assertInstalled("v1.0.0")
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	var observed []binaryCheckpoint
	f.gate.binaryCheckpoint = func(point binaryCheckpoint) {
		lock, err := f.gate.Store.LockHost(false, 0)
		if err == nil {
			_ = lock.Unlock()
		}
		if !errors.Is(err, state.ErrLocked) {
			t.Fatalf("host lock not exclusive at %s: %v", point, err)
		}
		observed = append(observed, point)
	}
	f.follow(0, FollowDeployed, "")
	if len(observed) != 5 {
		t.Fatalf("expected every checkpoint under the host lock: %v", observed)
	}
}

func TestBinaryRollbackToAdoptedFile(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	f.follow(0, FollowDeployed, "")
	res, err := f.gate.RollbackBinary(t.Context(), "tool")
	if err != nil || res.Tag != "v1.0.0" {
		t.Fatalf("rollback = %+v, %v", res, err)
	}
	f.assertInstalled("v1.0.0")
	if s := f.state(); s.InstalledAsset != nil || s.InstalledCommit != nil {
		t.Fatalf("rollback invented release metadata: %+v", s)
	}
	var record deployRecord
	if err := json.Unmarshal([]byte(f.recordLines()[1]), &record); err != nil {
		t.Fatal(err)
	}
	if record.DeployedRef != filepath.Base(f.keptPath("v1.0.0"))+"@sha256:"+testSum(f.assets["v1.0.0"]) || record.HeadSHA != nil {
		t.Fatalf("wrong adopted rollback record: %+v", record)
	}
	f.follow(0, FollowHeld, "rolled_back")
	if f.api.Load() != 1 || f.sum.Load() != 1 || f.dl.Load() != 1 {
		t.Fatal("automatic hold did not skip GitHub API and downloads")
	}
}

func TestBinaryUndoFailureLeavesRecoverableIntent(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	f.release(f.latest, "#!/bin/sh\ncase \"$0\" in */tool) exit 5;; esac\necho v1.1.0\n")
	backup := f.keptPath("v1.0.0")
	f.gate.binaryCheckpoint = func(point binaryCheckpoint) {
		if point == checkpointSwitched {
			if err := os.Rename(backup, backup+".moved"); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.follow(3, "", "")
	s := f.state()
	if s.Pending == nil || s.Pending.Phase != state.BinaryRollingBack || s.Pending.RollbackStep != "restore" ||
		s.Hold == nil || s.Hold.Reason != "start_failed" {
		t.Fatalf("failed restore lost recovery state: %+v", s)
	}
	line := f.recordLines()[0]
	f.assertRecord(line, "failure", f.latest, f.previousRef("v1.0.0"))
	if !strings.Contains(line, `"failed_step":"rollback_restore"`) {
		t.Fatalf("wrong rollback failure: %s", line)
	}
	f.follow(3, "", "")
	if err := os.Rename(backup+".moved", backup); err != nil {
		t.Fatal(err)
	}
	if _, err := f.gate.RecoverBinary(t.Context(), "tool"); ExitCode(err) != 1 {
		t.Fatalf("recover after repair = %v, want exit 1", err)
	}
	f.assertInstalled("v1.0.0")
	if lines := f.recordLines(); len(lines) != 1 || lines[0] != line {
		t.Fatalf("recovery changed the failure record: %v", lines)
	}
}

func TestBinaryStagePreservesOccupiedBackup(t *testing.T) {
	for _, kind := range []string{"different bytes", "matching bytes"} {
		t.Run(kind, func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			path := f.keptPath("v1.0.0")
			body := "independent file"
			if kind == "matching bytes" {
				body = f.assets["v1.0.0"]
			}
			f.write(path, body, 0o751)
			if err := os.Chmod(path, 0o751); err != nil {
				t.Fatal(err)
			}
			_, err := f.gate.FollowBinary(t.Context(), "tool")
			if ExitCode(err) != 1 || !strings.Contains(err.Error(), path) || f.state().Hold != nil || f.read(path) != body {
				t.Fatalf("follow = %v; occupied backup contains %q", err, f.read(path))
			}
			f.assertInstalled("v1.0.0")
		})
	}
}

func TestBinaryRecoverRefusesChangedInstallPath(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	crashBinaryAt(t, f, checkpointSwitched)
	original := f.path
	bin := f.gate.Cfg.Binary("tool")
	bin.Layout.File = original + "-replacement"
	f.write(bin.Layout.File, f.assets["v1.0.0"], 0o700)
	f.write(bin.Layout.File+".new", "independent staging file", 0o700)
	_, err := f.gate.RecoverBinary(t.Context(), "tool")
	if ExitCode(err) != 3 {
		t.Fatalf("recover after layout change = %v (exit %d), want exit 3", err, ExitCode(err))
	}
	if f.read(original) != f.assets[f.latest] || f.read(bin.Layout.File+".new") != "independent staging file" || f.state().Pending == nil {
		t.Fatal("layout mismatch modified a file or cleared the original intent")
	}
	bin.Layout.File = original
	if _, err := f.gate.RecoverBinary(t.Context(), "tool"); ExitCode(err) != 1 {
		t.Fatalf("recover with original layout = %v, want exit 1", err)
	}
	f.assertInstalled("v1.0.0")
}

func TestBinaryRecoverRepairsIncompleteStagedMode(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	crashBinaryAt(t, f, checkpointSwitched)
	s := f.state()
	s.Pending.Phase, s.Pending.RollbackStep = state.BinaryRollingBack, "restore"
	s.Pending.RestoreFrom = &s.Pending.Staged.Inode
	if err := f.gate.Store.SaveBinary("tool", s); err != nil {
		t.Fatal(err)
	}
	stage := binaryWorkPath(s.Pending, "restore")
	f.write(stage, f.assets["v1.0.0"], 0o600)
	info, err := os.Stat(stage)
	if err != nil {
		t.Fatal(err)
	}
	s.Pending.Staged = &state.BinaryWork{Path: stage, Inode: binaryInode(info)}
	s.Pending.StagedComplete = false
	if err := f.gate.Store.SaveBinary("tool", s); err != nil {
		t.Fatal(err)
	}
	if _, err := f.gate.RecoverBinary(t.Context(), "tool"); ExitCode(err) != 1 {
		t.Fatalf("recover = %v, want exit 1", err)
	}
	f.assertInstalled("v1.0.0")
	info, err = os.Stat(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o751 {
		t.Fatalf("restored file mode = %04o, want 0751", info.Mode().Perm())
	}
}

func crashBinaryAt(t *testing.T, f *releaseFixture, checkpoint binaryCheckpoint) {
	t.Helper()
	f.gate.binaryCheckpoint = func(point binaryCheckpoint) {
		if point == checkpoint {
			panic(checkpoint)
		}
	}
	defer func() {
		f.gate.binaryCheckpoint = nil
		if got := recover(); got != checkpoint {
			t.Fatalf("did not crash at %s: %v", checkpoint, got)
		}
	}()
	f.gate.FollowBinary(t.Context(), "tool")
}

func TestBinaryFollowReportsInstalledDrift(t *testing.T) {
	for _, drift := range []string{"missing", "different bytes", "non-executable"} {
		t.Run(drift, func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			f.follow(0, FollowDeployed, "")
			path := f.gate.Store.Path("tool")
			saved := f.read(path)
			switch drift {
			case "missing":
				if err := os.Remove(f.path); err != nil {
					t.Fatal(err)
				}
			case "different bytes":
				f.write(f.path, binaryScript("v9.9.9"), 0o700)
			case "non-executable":
				if err := os.Chmod(f.path, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			res, err := f.gate.FollowBinary(t.Context(), "tool")
			if ExitCode(err) != 1 || !strings.Contains(err.Error(), "drift") {
				t.Fatalf("follow with %s = %+v, %v; want exit 1", drift, res, err)
			}
			if f.read(path) != saved || f.read(f.keptPath("v1.0.0")) != f.assets["v1.0.0"] ||
				f.api.Load() != 1 || f.sum.Load() != 1 || f.dl.Load() != 1 {
				t.Fatal("drift check modified state, backups, or requested status/downloads")
			}
		})
	}
}

func TestBinarySameTagDeployKeepsBothBuilds(t *testing.T) {
	f := newReleaseFixture(t)
	f.path = filepath.Join(filepath.Dir(f.path), strings.Repeat("x", 200))
	f.gate.Cfg.Binary("tool").Layout.File = f.path
	f.old()
	f.latest = "v1.0.0"
	f.follow(0, FollowUpToDate, "")
	original := f.assets[f.latest]
	oldPath := f.keptPath(f.latest)
	f.release(f.latest, original+"# rebuilt\n")
	f.gate.binaryCheckpoint = func(point binaryCheckpoint) {
		if point != checkpointStarting {
			return
		}
		work := filepath.Base(f.state().Pending.BackupWork.Path)
		if len(work) >= 32 || !strings.HasPrefix(work, config.BinaryWorkPrefix(f.path)) {
			t.Fatalf("unbounded or incorrectly scoped work name: %q", work)
		}
	}
	res, err := f.gate.DeployBinary(t.Context(), "tool", f.latest)
	if err != nil || res.Action != FollowDeployed || f.read(oldPath) != original {
		t.Fatalf("same-tag deploy = %+v, %v", res, err)
	}
	f.assertInstalled(f.latest)
	f.gate.binaryCheckpoint = nil
	rebuiltPath := f.keptPath(f.latest)
	res, err = f.gate.RollbackBinary(t.Context(), "tool")
	if err != nil || res.Action != FollowDeployed || f.read(f.path) != original || f.read(rebuiltPath) != f.assets[f.latest] {
		t.Fatalf("same-tag rollback = %+v, %v", res, err)
	}
	if oldPath == rebuiltPath {
		t.Fatal("same tag builds share a rollback path")
	}
}

func TestBinaryRecoverPreservesForeignStageAfterCreateRace(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	crashBinaryAt(t, f, checkpointStarting)
	// Keep the original inode alive so the replacement cannot accidentally
	// acquire its inode number from the filesystem.
	path := f.state().Pending.Staged.Path
	if err := os.Rename(path, path+".moved"); err != nil {
		t.Fatal(err)
	}
	f.write(path, "independent file", 0o600)
	if _, err := f.gate.RecoverBinary(t.Context(), "tool"); ExitCode(err) != 3 {
		t.Fatalf("recover = %v, want exit 3", err)
	}
	if f.read(path) != "independent file" || f.state().Pending == nil {
		t.Fatal("recover modified a foreign file or cleared its pending intent")
	}
}

func TestBinaryRecoverRemovesUnpublishedBackupLink(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	crashBinaryAt(t, f, checkpointStarting)
	p := f.state().Pending
	path := p.BackupWork.Path
	// Reproduce the interval after the backup was published but before the
	// private name was removed by linking the kept inode back to that name.
	if err := os.Link(p.Previous.Path, path); err != nil {
		t.Fatal(err)
	}
	if _, err := f.gate.RecoverBinary(t.Context(), "tool"); ExitCode(err) != 1 {
		t.Fatalf("recover = %v, want exit 1", err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("temporary backup link survived recovery: %v", err)
	}
	if f.read(p.Previous.Path) != f.assets["v1.0.0"] {
		t.Fatal("published backup was changed by cleanup")
	}
}

func TestBinaryRefusesChangedInstallDirectoryBeforeSwitch(t *testing.T) {
	f := newReleaseFixture(t)
	dir := filepath.Join(filepath.Dir(f.path), "bin")
	other, moved := dir+"-other", dir+"-moved"
	for _, path := range []string{dir, other} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	f.path = filepath.Join(dir, "tool")
	f.gate.Cfg.Binary("tool").Layout.File = f.path
	f.old()
	f.write(filepath.Join(other, "tool"), f.assets["v1.0.0"], 0o751)
	f.write(filepath.Join(other, "tool.new"), "foreign", 0o600)
	f.gate.binaryCheckpoint = func(point binaryCheckpoint) {
		if point == checkpointStarting {
			if err := os.Rename(dir, moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(other, dir); err != nil {
				t.Fatal(err)
			}
		}
	}
	_, err := f.gate.FollowBinary(t.Context(), "tool")
	if ExitCode(err) != 1 || !strings.Contains(err.Error(), "install directory changed during the run") {
		t.Fatalf("follow after parent replacement = %v, want exit 1 and changed directory error", err)
	}
	s := f.state()
	if s.Pending != nil || s.Hold != nil || s.InstalledTag != "v1.0.0" {
		t.Fatalf("unexpected state after directory change: %+v", s)
	}
	if f.read(f.path) != f.assets["v1.0.0"] || f.read(filepath.Join(moved, "tool")) != f.assets["v1.0.0"] ||
		f.read(filepath.Join(other, "tool.new")) != "foreign" {
		t.Fatal("directory drift altered an installed or independent file")
	}
	if _, err := os.Lstat(filepath.Join(moved, "tool.new")); !os.IsNotExist(err) {
		t.Fatalf("operation staging file survived cleanup: %v", err)
	}
}

func TestBinaryFollowReportsDriftBeforeStatus(t *testing.T) {
	f := newReleaseFixture(t)
	f.follow(0, FollowDeployed, "")
	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	f.latest, f.status = "v1.2.0", "pending"
	f.release(f.latest, binaryScript(f.latest))
	before := f.requests.Load()
	res, err := f.gate.FollowBinary(t.Context(), "tool")
	if ExitCode(err) != 1 || !strings.Contains(err.Error(), "drift") || f.requests.Load() != before {
		t.Fatalf("follow after drift = %+v, %v; sent %d requests", res, err, f.requests.Load()-before)
	}
}

func TestBinaryFailedExplicitDeployPreservesHold(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	f.follow(0, FollowDeployed, "")
	if _, err := f.gate.RollbackBinary(t.Context(), "tool"); err != nil {
		t.Fatal(err)
	}
	lock, err := f.gate.Store.LockHost(false, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	f.gate.HostLockWait = time.Millisecond
	if _, err := f.gate.DeployBinary(t.Context(), "tool", f.latest); ExitCode(err) != 75 {
		t.Fatalf("contended explicit deploy = %v, want exit 75", err)
	}
	s := f.state()
	if s.Hold == nil || s.Hold.Tag != f.latest || s.Hold.Reason != "rolled_back" {
		t.Fatalf("contended explicit deploy lost the hold: %+v", s.Hold)
	}
	f.follow(0, FollowHeld, "rolled_back")
}

type checkedInstallDirectory struct {
	installDirectory
	sync func() error
	open func(string)
}

func (d checkedInstallDirectory) Sync() error {
	if d.sync != nil {
		return d.sync()
	}
	return d.installDirectory.Sync()
}

func (d checkedInstallDirectory) OpenFile(name string, flags int, mode uint32) (*os.File, error) {
	if d.open != nil {
		d.open(name)
	}
	return d.installDirectory.OpenFile(name, flags, mode)
}

func TestBinaryAbsentRestoreRequiresDirectorySync(t *testing.T) {
	f := newReleaseFixture(t)
	p := &state.BinaryIntent{InstallPath: f.path}
	dir, err := openInstallDirectory(filepath.Dir(f.path))
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	r := binaryRun{Gate: f.gate, bin: f.gate.Cfg.Binary("tool"), path: f.path,
		root: checkedInstallDirectory{installDirectory: dir, sync: func() error { return os.ErrPermission }}}
	if err := r.restorePrevious(t.Context(), p); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("absent restore with an unsyncable install directory = %v, want permission error", err)
	}
}

func TestBinaryStageJournalFailureLeavesPublicNameFree(t *testing.T) {
	f := newReleaseFixture(t)
	r, lock, err := f.gate.beginBinary("tool")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	if err := r.openInstallDir(); err != nil {
		t.Fatal(err)
	}
	defer r.root.Close()
	ctx := t.Context()
	files, err := openBinaryFiles(ctx, f.path, r.root)
	if err != nil {
		t.Fatal(err)
	}
	source := f.path + "-source"
	body := f.assets[f.latest]
	f.write(source, body, 0o751)
	target := state.BinaryRelease{Path: source, SHA256: testSum(body)}
	p := state.BinaryIntent{OpID: state.NewOpID(), InstallPath: f.path, Phase: state.BinaryRollingBack}
	if err := r.saveIntent(&p); err != nil {
		t.Fatal(err)
	}
	unpublished := p
	// Fail the journal write after exclusive creation. Recovery sees only
	// the old intent, as it would if the process died in that window.
	dir := f.gate.Store.Dir
	if err := os.Rename(dir, dir+"-away"); err != nil {
		t.Fatal(err)
	}
	err = r.ensureStaged(ctx, files, &unpublished, target)
	if restoreErr := os.Rename(dir+"-away", dir); restoreErr != nil {
		t.Fatal(restoreErr)
	}
	if err == nil {
		t.Fatal("staging succeeded without a writable journal")
	}
	stage := f.path + ".new"
	if _, err := os.Lstat(stage); !os.IsNotExist(err) {
		t.Fatalf("uncommitted work occupied the public stage: %v", err)
	}
	if err := r.ensureStaged(ctx, files, &p, target); err != nil {
		t.Fatalf("recreating the stage from the durable intent: %v", err)
	}
	if f.read(p.Staged.Path) != body {
		t.Fatal("retried stage did not contain the candidate")
	}
	if _, err := os.Lstat(stage); !os.IsNotExist(err) {
		t.Fatalf("retry created a public stage: %v", err)
	}
}

func TestBinaryStageDoesNotWriteReplacementDirectory(t *testing.T) {
	for _, checkpoint := range []binaryCheckpoint{checkpointStaging, checkpointStageCreated} {
		t.Run(string(checkpoint), func(t *testing.T) {
			f := newReleaseFixture(t)
			dir := filepath.Join(filepath.Dir(f.path), "bin")
			other, moved := dir+"-other", dir+"-moved"
			for _, path := range []string{dir, other} {
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			f.path = filepath.Join(dir, "tool")
			f.gate.Cfg.Binary("tool").Layout.File = f.path
			f.old()
			f.write(filepath.Join(other, "tool"), f.assets["v1.0.0"], 0o751)
			f.gate.binaryCheckpoint = func(point binaryCheckpoint) {
				if point != checkpoint {
					return
				}
				if err := os.Rename(dir, moved); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(other, dir); err != nil {
					t.Fatal(err)
				}
			}
			_, err := f.gate.FollowBinary(t.Context(), "tool")
			if ExitCode(err) != 1 || !strings.Contains(err.Error(), "install directory changed during the run") {
				t.Fatalf("follow = %v, want install directory change", err)
			}
			for _, path := range []string{f.path + ".new", f.keptPath("v1.0.0"), filepath.Join(moved, "tool.new")} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Errorf("unexpected file %s after abort: %v", path, err)
				}
			}
			if f.read(f.path) != f.assets["v1.0.0"] || f.state().Pending != nil || f.state().Hold != nil {
				t.Fatal("directory replacement changed the installed binary, left an intent, or held the release")
			}
		})
	}
}

func TestBinaryAlreadyRestoredRequiresDirectorySync(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	f.release(f.latest, "#!/bin/sh\ncase \"$0\" in */tool) exit 5;; esac\necho v1.1.0\n")
	crashBinaryAt(t, f, checkpointRestoreRenamed)
	if got := f.read(f.path); got != f.assets["v1.0.0"] {
		t.Fatalf("rollback rename did not restore the old bytes: %q", got)
	}
	pending := f.state().Pending
	if pending.Phase != state.BinaryRollingBack {
		t.Fatalf("phase = %s, want rolling_back", pending.Phase)
	}
	failSync, syncs := true, 0
	f.gate.binaryOpenDir = func(path string) (installDirectory, error) {
		dir, err := openInstallDirectory(path)
		if err != nil {
			return nil, err
		}
		return checkedInstallDirectory{installDirectory: dir, sync: func() error {
			syncs++
			if f.state().Pending == nil {
				t.Fatal("cleared intent before directory sync")
			}
			if failSync {
				return os.ErrPermission
			}
			return dir.Sync()
		}}, nil
	}
	if _, err := f.gate.RecoverBinary(t.Context(), "tool"); ExitCode(err) != 3 || syncs == 0 || f.state().Pending == nil {
		t.Fatalf("recover after sync failure = %v; syncs=%d", err, syncs)
	}
	failSync = false
	if _, err := f.gate.RecoverBinary(t.Context(), "tool"); ExitCode(err) != 1 {
		t.Fatalf("recover after sync restored = %v, want exit 1", err)
	}
	f.assertInstalled("v1.0.0")
}

func TestBinaryCrashBetweenExclusiveCreateAndInodeJournal(t *testing.T) {
	for _, phase := range []state.BinaryPhase{state.BinaryStaging, state.BinaryRollingBack} {
		t.Run(string(phase), func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			public := f.path + ".new"
			f.write(public, "independent file", 0o600)
			if phase == state.BinaryRollingBack {
				f.release(f.latest, "#!/bin/sh\ncase \"$0\" in */tool) exit 5;; esac\necho v1.1.0\n")
			}
			var diagnostics strings.Builder
			f.gate.Log = &diagnostics
			f.gate.binaryCheckpoint = func(point binaryCheckpoint) {
				if point == checkpointStageCreated && f.state().Pending.Phase == phase {
					panic(point)
				}
			}
			func() {
				defer func() {
					if got := recover(); got != checkpointStageCreated {
						t.Fatalf("did not stop between create and inode journal: %v", got)
					}
				}()
				f.gate.FollowBinary(t.Context(), "tool")
			}()
			f.gate.binaryCheckpoint = nil
			p := f.state().Pending
			if p.Staged == nil || p.Staged.Inode != (state.BinaryInode{}) || p.StagedComplete || f.read(p.Staged.Path) != "" {
				t.Fatalf("expected an empty, reserved private file: %+v", p)
			}
			if _, err := f.gate.RecoverBinary(t.Context(), "tool"); ExitCode(err) != 1 {
				t.Fatalf("recover = %v, want exit 1", err)
			}
			f.assertInstalled("v1.0.0")
			if f.read(public) != "independent file" || !strings.Contains(diagnostics.String(), p.Staged.Path) {
				t.Fatal("recover used the public file or omitted the private-file diagnostic")
			}
			if phase == state.BinaryStaging {
				if _, err := f.gate.DeployBinary(t.Context(), "tool", f.latest); err != nil {
					t.Fatalf("next explicit deploy: %v", err)
				}
				if f.read(public) != "independent file" {
					t.Fatal("next deploy modified the public file")
				}
			}
		})
	}
}

func TestBinaryInstallUsesOneRelativeDirectoryHandle(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	handles, opens := 0, map[string]int{}
	f.gate.binaryOpenDir = func(path string) (installDirectory, error) {
		handles++
		if path != filepath.Dir(f.path) {
			t.Fatalf("opened unexpected install directory %q", path)
		}
		dir, err := openInstallDirectory(path)
		if err != nil {
			return nil, err
		}
		return checkedInstallDirectory{installDirectory: dir, open: func(name string) {
			if filepath.IsAbs(name) || filepath.Base(name) != name {
				t.Fatalf("install directory opened a non-leaf name %q", name)
			}
			opens[name]++
		}}, nil
	}
	f.follow(0, FollowDeployed, "")
	f.assertInstalled(f.latest)
	var stage, backup bool
	for name := range opens {
		stage = stage || strings.HasSuffix(name, ".stage")
		backup = backup || strings.HasSuffix(name, ".backup")
	}
	if handles != 1 || !stage || !backup || opens[filepath.Base(f.path)] < 3 {
		t.Fatalf("install handles=%d, relative opens=%v", handles, opens)
	}
}
