package deploy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mgh3326/shiftgate/internal/config"
	"github.com/mgh3326/shiftgate/internal/state"
)

func (f *releaseFixture) unit() *config.Binary {
	dir := filepath.Dir(f.path)
	pid := filepath.Join(dir, "pid")
	f.write(pid, "42", 0o600)
	f.write(filepath.Join(dir, "systemctl"), fmt.Sprintf(`#!/bin/sh
[ "$*" = '--user show tool.service -p ActiveState -p MainPID' ] || exit 98
printf 'MainPID=%%s\nActiveState=active\n' "$(cat %q)"
`, pid), 0o700)
	f.t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	b := f.gate.Cfg.Binary("tool")
	b.Unit = &config.BinaryUnit{Name: "tool.service", Scope: "user"}
	b.Restart = []string{"/usr/bin/true"}
	return b
}

func TestBinaryUnitDeployment(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	b := f.unit()
	dir := filepath.Dir(f.path)
	trace, hook := filepath.Join(dir, "trace"), filepath.Join(dir, "hook")
	f.write(hook, fmt.Sprintf(`#!/bin/sh
: <&4 || exit 78
name=$1
shift
# Preflight runs before the host lock, so host fd 5 is absent there: this is the
# acceptance item 5 fixture exception (PR #33).
[ "$name" = preflight ] || : <&5 || exit 78
case "$name" in
	preflight) [ "$("$3")" = v1.1.0 ] && [ "$("$4")" = v1.0.0 ] || exit 79;;
	restart) [ "$("$3")" = v1.1.0 ] || exit 80;;
esac
printf '%%s %%s\n' "$name" "$*" >> %q
echo HIDDEN-HOOK-STDOUT
echo HIDDEN-HOOK-STDERR >&2
[ "$name" != after_ready ] || exit 6
`, trace), 0o700)
	command := func(name string, extra ...string) []string {
		return append([]string{hook, name, "{op_id}", "{phase}"}, extra...)
	}
	b.Restart = command("restart", "{path}")
	b.Hooks = config.BinaryHooks{
		Preflight: [][]string{command("preflight", "{candidate}", "{path}", "{tag}", "{previous_tag}", "{sha8}", "{sha12}")},
		Gate:      command("gate"), Ready: command("ready", "{unit}"),
		AfterReady: command("after_ready"), Health: command("health", "{pid}"),
	}
	b.HealthWindow = &config.BinaryHealthWindow{Duration: config.Duration(60 * time.Millisecond), Interval: config.Duration(20 * time.Millisecond)}
	var log bytes.Buffer
	f.gate.Log = &log
	f.follow(0, FollowDeployed, "")
	f.assertInstalled("v1.1.0")
	id := f.state().LastOp.OpID
	fixed := []string{
		"preflight " + id + " forward " + filepath.Join(f.gate.Store.Dir, "tool", "dl", f.latest, "tool_"+f.latest) + " " + f.path + " v1.1.0 v1.0.0 " + testCommit[:8] + " " + testCommit[:12],
		"gate " + id + " forward", "gate " + id + " forward", "restart " + id + " forward " + f.path,
		"ready " + id + " forward tool.service", "after_ready " + id + " forward",
	}
	lines := strings.Split(strings.TrimSpace(f.read(trace)), "\n")
	if len(lines) < len(fixed)+2 || !slices.Equal(lines[:len(fixed)], fixed) {
		t.Fatalf("unexpected hook order/argv: %q", lines)
	}
	for _, line := range lines[len(fixed):] {
		if want := "health " + id + " forward 42"; line != want {
			t.Fatalf("health saw %q, want %q", line, want)
		}
	}
	if got := log.String(); strings.Contains(got, "HIDDEN-HOOK") || !strings.Contains(got, "hook after_ready: rc 6") {
		t.Fatalf("unexpected log: %q", got)
	}
	records := f.recordLines()
	if len(records) != 1 {
		t.Fatalf("records: %q", records)
	}
	f.assertRecord(records[0], "success", "v1.1.0", f.previousRef("v1.0.0"))
}

func TestBinaryUnitBeforeSwitch(t *testing.T) {
	for _, step := range []string{"no previous", "preflight", "early gate", "authoritative gate", "gate error"} {
		t.Run(step, func(t *testing.T) {
			f := newReleaseFixture(t)
			b := f.unit()
			if step == "no previous" {
				f.follow(1, "", "")
				if _, err := f.gate.Store.LoadBinary("tool"); err != state.ErrNoState || f.requests.Load() != 0 {
					t.Fatalf("missing previous build should refuse before GitHub or journal: %v", err)
				}
			} else {
				f.old()
				original, err := os.Stat(f.path)
				if err != nil {
					t.Fatal(err)
				}
				switch step {
				case "preflight":
					b.Hooks.Preflight = [][]string{{"/usr/bin/false"}}
					f.follow(1, "", "")
				case "early gate":
					b.Hooks.Gate = []string{"/bin/sh", "-c", "exit 3"}
					f.gate.binaryCheckpoint = func(point binaryCheckpoint) { t.Fatalf("early gate reached %s", point) }
					f.follow(0, FollowWaiting, "gate")
				case "gate error":
					b.Hooks.Gate = []string{"/bin/sh", "-c", "exit 11"}
					f.follow(1, "", "")
				case "authoritative gate":
					b.Hooks.Gate = []string{"/bin/sh", "-c", `if [ -f "$1" ]; then test -f "$(dirname "$2")"/.*.stage || exit 9; exit 3; fi; touch "$1"`, "gate", f.ready + "-gate", "{path}"}
					f.follow(0, FollowWaiting, "gate")
				}
				f.assertInstalled("v1.0.0")
				info, err := os.Stat(f.path)
				if err != nil || !os.SameFile(original, info) {
					t.Fatalf("installed inode changed: %v", err)
				}
				if s := f.state(); step == "preflight" {
					if s.Hold == nil || s.Hold.Reason != "preflight_failed" {
						t.Fatalf("wrong hold: %+v", s.Hold)
					}
					f.assertFailedUnitRecord("5", "preflight")
				} else if s.Hold != nil || s.LastOp != nil {
					t.Fatalf("refusal left a hold or outcome: %+v", s)
				}
			}
			staged, err := filepath.Glob(filepath.Join(filepath.Dir(f.path), config.BinaryWorkPrefix(f.path)+"*"))
			if err != nil || len(staged) != 0 {
				t.Fatalf("staging files remain: %v, %v", staged, err)
			}
			if step != "preflight" {
				if _, err := os.Stat(f.records); !os.IsNotExist(err) {
					t.Fatalf("unexpected record: %v", err)
				}
			}
		})
	}
}

func (f *releaseFixture) assertFailedUnitRecord(step, name string) {
	f.t.Helper()
	lines := f.recordLines()
	matching := 0
	for _, line := range lines {
		var keys map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &keys); err != nil || len(keys) != 15 {
			f.t.Fatalf("wrong record schema: %s, %v", line, err)
		}
		var rec deployRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			f.t.Fatal(err)
		}
		if rec.Result == "failure" && rec.FailedStep != nil && *rec.FailedStep == step &&
			rec.FailedStepName != nil && *rec.FailedStepName == name {
			matching++
		}
	}
	if matching != 1 {
		f.t.Fatalf("want one failure record for %s/%s: %q", step, name, lines)
	}
}

// tracedUnit runs the real hook runner against local commands. Each command
// records the installed version, phase, operation ID and health PID.
func (f *releaseFixture) tracedUnit(actions string) (*config.Binary, string) {
	b := f.unit()
	trace := f.ready + "-hooks"
	hook := f.ready + "-hook"
	f.write(hook, fmt.Sprintf(`#!/bin/sh
: <&4 && : <&5 || exit 78
version=$("$4") || exit 79
printf '%%s %%s %%s %%s %%s\n' "$1" "$2" "$3" "$version" "$5" >> %q
case "$1:$2" in
%s
esac
`, trace, actions), 0o700)
	command := func(name, pid string) []string {
		return []string{hook, name, "{phase}", "{op_id}", "{path}", pid}
	}
	b.Restart = command("restart", "-")
	b.Hooks.Ready = command("ready", "-")
	b.Hooks.Health = command("health", "{pid}")
	b.HealthWindow = &config.BinaryHealthWindow{Duration: config.Duration(40 * time.Millisecond), Interval: config.Duration(20 * time.Millisecond)}
	return b, trace
}

func (f *releaseFixture) assertUnitRestored(original, reason string) {
	f.t.Helper()
	s := f.state()
	if s.Pending != nil || s.Hold == nil || s.Hold.Tag != f.latest || s.Hold.Reason != reason {
		f.t.Fatalf("expected cleared intent and %s hold on %s: pending=%+v hold=%+v", reason, f.latest, s.Pending, s.Hold)
	}
	f.assertInstalled("v1.0.0")
	if f.read(f.path) != original {
		f.t.Fatal("original bytes were not restored")
	}
}

func TestBinaryUnitAfterSwitch(t *testing.T) {
	for _, tc := range []struct{ name, action, step, failed, hold string }{
		{"restart", "restart:forward) exit 6;;", "8", "restart", "start_failed"},
		{"ready", "ready:forward) exit 6;;", "9", "ready", "health_failed"},
		{"pid change after ready", `ready:forward) echo 43 > "$(dirname "$4")/pid";;`, "9", "ready", "health_failed"},
		{"pid change during window", "health:forward) echo 43 > \"$(dirname \"$4\")/pid\";;", "9", "health", "health_failed"},
		{"missing MainPID", "restart:forward) echo 0 > \"$(dirname \"$4\")/pid\";;", "9", "main_pid", "health_failed"},
		{"forward timeout", "health:forward) exec sleep 10;;", "9", "health", "health_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			original := f.read(f.path)
			b, trace := f.tracedUnit(tc.action + "\nrestart:rollback) echo 44 > \"$(dirname \"$4\")/pid\";;")
			if tc.name == "missing MainPID" || tc.name == "forward timeout" {
				timeout := config.Duration(5 * time.Second)
				b.Timeout = &timeout
			}
			f.follow(1, "", "")
			f.assertUnitRestored(original, tc.hold)
			f.assertFailedUnitRecord(tc.step, tc.failed)
			assertRollbackTrace(t, f.read(trace), f.state().LastOp.OpID, "v1.0.0", "44")
		})
	}
}

func assertRollbackTrace(t *testing.T, trace, opID, version, pid string) {
	t.Helper()
	var rollback []string
	for _, line := range strings.Split(strings.TrimSpace(trace), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 5 || fields[2] != opID {
			t.Fatalf("unexpected hook invocation: %s", line)
		}
		if fields[1] == "rollback" {
			if fields[3] != version {
				t.Fatalf("rollback hook saw the wrong build: %s", line)
			}
			rollback = append(rollback, fields[0]+" "+fields[4])
		}
	}
	if len(rollback) < 4 || rollback[0] != "restart -" || rollback[1] != "ready -" {
		t.Fatalf("expected restart, ready and a window on rollback: %q", rollback)
	}
	for _, sample := range rollback[2:] {
		if sample != "health "+pid {
			t.Fatalf("unexpected rollback health sample: %q", sample)
		}
	}
}

func TestBinaryUnitRollbackHealthFailure(t *testing.T) {
	for _, tc := range []struct{ step, cursor, action string }{
		{unitReady, unitReady, "ready:*) exit 6;;"},
		{unitCheckPID, unitPinPID, `ready:forward) exit 6;; ready:rollback) echo 43 > "$(dirname "$4")/pid";;`},
		{unitWindow, unitWindow, "ready:forward|health:rollback) exit 6;;"},
	} {
		t.Run(tc.step, func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			f.tracedUnit(tc.action)
			f.follow(3, "", "")
			f.assertUnitRollbackCursor(tc.cursor)
			f.assertFailedUnitRecord("rollback_health", tc.step)
		})
	}
}

func TestBinaryUnitRollbackRetryAfterHealthFailure(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	original := f.read(f.path)
	flag := filepath.Join(filepath.Dir(f.path), "reject-rollback")
	f.write(flag, "", 0o600)
	_, trace := f.tracedUnit(fmt.Sprintf("ready:forward) exit 6;; ready:rollback) [ ! -e %q ] || exit 6;;", flag))
	f.follow(3, "", "")
	f.assertStoppedUnitRollback(unitReady, "rollback_health")
	f.recoverUnit(3)
	f.assertStoppedUnitRollback(unitReady, "rollback_health")
	if err := os.Remove(flag); err != nil {
		t.Fatal(err)
	}
	f.recoverUnit(1)
	f.assertUnitRestored(original, "health_failed")
	if lines := f.recordLines(); len(lines) != 2 {
		t.Fatalf("want two failure records: %q", lines)
	}
	f.assertFailedUnitRecord("9", "ready")
	f.assertFailedUnitRecord("rollback_health", "ready")
	if got := strings.Count(f.read(trace), "restart rollback "); got != 1 {
		t.Fatalf("recovery restarted the unit %d times", got)
	}
}

func TestBinaryUnitRollbackRepinsChangedPID(t *testing.T) {
	for _, step := range []string{unitCheckPID, unitWindow} {
		t.Run(step, func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			original := f.read(f.path)
			hook := "ready:rollback"
			if step == unitWindow {
				hook = "health:rollback"
			}
			_, trace := f.tracedUnit(fmt.Sprintf(`ready:forward) exit 6;;
%s) echo 43 > "$(dirname "$4")/pid";;`, hook))
			f.follow(3, "", "")
			f.assertFailedUnitRecord("rollback_health", step)
			f.recoverUnit(1)
			f.assertUnitRestored(original, "health_failed")
			log := f.read(trace)
			if strings.Count(log, "restart rollback ") != 1 || strings.Count(log, "ready rollback ") != 2 ||
				strings.Count(log, " v1.0.0 43\n") < 2 {
				t.Fatalf("want readiness and window on replacement PID without another restart: %s", log)
			}
		})
	}
}

func TestBinaryUnitRollbackRecordsEachFailedStep(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	flag := filepath.Join(filepath.Dir(f.path), "reject-ready")
	f.write(flag, "", 0o600)
	f.tracedUnit(fmt.Sprintf("ready:forward|health:rollback) exit 6;; ready:rollback) [ ! -e %q ] || exit 6;;", flag))
	f.follow(3, "", "")
	if err := os.Remove(flag); err != nil {
		t.Fatal(err)
	}
	f.recoverUnit(3)
	f.recoverUnit(3)
	f.assertFailedUnitRecord("9", "ready")
	f.assertFailedUnitRecord("rollback_health", "ready")
	f.assertFailedUnitRecord("rollback_health", "health")
}

func TestBinaryUnitRollbackKeepsLegacyForwardRecord(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		delivered, rollbackFails bool
	}{
		{"delivered", true, false},
		{"pending delivery", false, false},
		{"delivered before rollback failure", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			flag := filepath.Join(filepath.Dir(f.path), "reject-ready")
			b, _ := f.tracedUnit(fmt.Sprintf("ready:rollback) [ ! -e %q ] || exit 6;;", flag))
			f.interruptUnitAt(checkpointVerifying)
			s := f.state()
			p := s.Pending
			p.FailedStep, p.RecordHandled = "ready", tc.delivered
			r := binaryRun{Gate: f.gate, bin: b, cur: s}
			var err error
			p.Record, err = r.binaryRecordPayload(context.Background(), p, "failure", "9", "ready")
			if err != nil {
				t.Fatal(err)
			}
			if err := r.saveIntent(p); err != nil {
				t.Fatal(err)
			}
			saved := string(p.Record)
			if tc.delivered {
				f.write(f.records, saved+"\n", 0o600)
			}
			if tc.rollbackFails {
				f.write(flag, "", 0o600)
				f.recoverUnit(3)
				if err := os.Remove(flag); err != nil {
					t.Fatal(err)
				}
			}
			f.recoverUnit(1)
			f.assertInstalled("v1.0.0")
			lines := f.recordLines()
			if tc.rollbackFails {
				if len(lines) != 2 {
					t.Fatalf("want the original failure and one rollback failure, got %q", lines)
				}
				lines = lines[:1]
			}
			if len(lines) != 1 || lines[0] != saved {
				t.Fatalf("want the original forward failure payload once, got %q", lines)
			}
		})
	}
}

func (f *releaseFixture) blockUnitRecords() {
	f.t.Helper()
	queue := f.gate.recordDir("tool")
	if err := os.MkdirAll(filepath.Dir(queue), 0o700); err != nil {
		f.t.Fatal(err)
	}
	f.write(queue, "blocks retry directory", 0o600)
	if err := os.Remove(f.ready); err != nil {
		f.t.Fatal(err)
	}
}

func TestBinaryUnitRollbackRestartsWhileRecordsPathBlocked(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	flag := filepath.Join(filepath.Dir(f.path), "reject-restart")
	f.write(flag, "", 0o600)
	_, trace := f.tracedUnit(fmt.Sprintf("ready:forward) exit 6;; restart:rollback) [ ! -e %q ] || exit 6;;", flag))
	f.blockUnitRecords()
	var log bytes.Buffer
	f.gate.Log = &log
	f.follow(3, "", "")
	if err := os.Remove(flag); err != nil {
		t.Fatal(err)
	}
	f.recoverUnit(1)
	f.assertInstalled("v1.0.0")
	if log := f.read(trace); strings.Count(log, "restart rollback ") != 2 || !strings.Contains(log, "health rollback ") {
		t.Fatalf("restart and health did not run after the failure: %s", log)
	}
	if _, err := os.Stat(f.records); !os.IsNotExist(err) || strings.Count(log.String(), "drop record for op ") != 2 {
		t.Fatalf("dropped records were retried or not logged: %v, %q", err, log.String())
	}
}

func (f *releaseFixture) assertStoppedUnitRollback(step, failed string) {
	f.t.Helper()
	f.assertUnitRollbackCursor(step)
	f.assertFailedUnitRecord(failed, step)
}

func (f *releaseFixture) assertUnitRollbackCursor(step string) {
	f.t.Helper()
	s := f.state()
	if s.Pending == nil || s.Pending.Phase != state.BinaryRollingBack || s.Pending.RollbackStep != step ||
		s.Hold == nil || s.Hold.Tag != f.latest || s.Hold.Reason != "health_failed" {
		f.t.Fatalf("wrong stopped rollback: pending=%+v hold=%+v", s.Pending, s.Hold)
	}
}

func TestBinaryUnitRollbackRestoreOrRestartFailure(t *testing.T) {
	for _, tc := range []struct{ name, action, step, failed string }{
		{"restore", "ready:forward) exit 6;;", unitRestore, "rollback_restore"},
		{"restart", "ready:forward|restart:rollback) exit 6;;", unitRestart, "rollback_restart"},
		{"restart timeout", "ready:forward) exit 6;; restart:rollback) exec sleep 10;;", unitRestart, "rollback_restart"},
		{"restore timeout", "ready:forward) exit 6;;", unitRestore, "rollback_restore"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			b, _ := f.tracedUnit(tc.action)
			timeout := config.Duration(5 * time.Second)
			if strings.HasSuffix(tc.name, "timeout") {
				b.Timeout = &timeout
			}
			if tc.name == "restore" {
				f.gate.binaryOpenDir = func(path string) (installDirectory, error) {
					dir, err := openInstallDirectory(path)
					if err != nil {
						return nil, err
					}
					return checkedInstallDirectory{installDirectory: dir, sync: func() error {
						if p := f.state().Pending; p != nil && p.Phase == state.BinaryRollingBack {
							return os.ErrPermission
						}
						return dir.Sync()
					}}, nil
				}
			}
			if tc.name == "restore timeout" {
				f.gate.binaryCheckpoint = func(point binaryCheckpoint) {
					if point == "rollback_restore" {
						time.Sleep(timeout.D())
					}
				}
			}
			f.follow(3, "", "")
			f.assertStoppedUnitRollback(tc.step, tc.failed)
		})
	}
}

func (f *releaseFixture) recoverUnit(code int) {
	f.t.Helper()
	if _, err := f.gate.RecoverBinary(f.t.Context(), "tool"); ExitCode(err) != code {
		f.t.Fatalf("recover = %v, want exit %d", err, code)
	}
}

func (f *releaseFixture) interruptUnitAt(point binaryCheckpoint) {
	f.t.Helper()
	f.gate.binaryCheckpoint = func(got binaryCheckpoint) {
		if got == point {
			panic(got)
		}
	}
	func() {
		defer func() {
			if got := recover(); got != point {
				f.t.Fatalf("expected interruption at %s, got %v", point, got)
			}
		}()
		f.gate.FollowBinary(f.t.Context(), "tool")
	}()
	f.gate.binaryCheckpoint = nil
}

func TestBinaryUnitRecoverAtSwitch(t *testing.T) {
	for _, tc := range []struct {
		point                  binaryCheckpoint
		recordStep, recordName string
	}{
		{checkpointStarting, "8", "switch"},
		{checkpointSwitched, "8", "switch"},
		{checkpointRestartReturned, "8", "restart"},
		{checkpointRestartSaved, "8", "restart"},
		{checkpointVerifying, "9", "verifying"},
	} {
		t.Run(string(tc.point), func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			_, trace := f.tracedUnit("")
			original := f.read(f.path)
			f.interruptUnitAt(tc.point)
			p := f.state().Pending
			if p == nil || p.RestartDone != (tc.point == checkpointRestartSaved || tc.point == checkpointVerifying) {
				t.Fatalf("wrong restart journal: %+v", p)
			}
			f.follow(3, "", "")
			f.recoverUnit(1)
			f.assertInstalled("v1.0.0")
			f.assertFailedUnitRecord(tc.recordStep, tc.recordName)
			if tc.point != checkpointStarting {
				hold := "start_failed"
				if tc.point == checkpointVerifying {
					hold = "health_failed"
				}
				f.assertUnitRestored(original, hold)
				assertRollbackTrace(t, f.read(trace), p.OpID, "v1.0.0", "42")
			}
		})
	}
}

func TestBinaryUnitRollbackReplay(t *testing.T) {
	for _, tc := range []struct {
		point                 binaryCheckpoint
		step                  string
		restored, restartDone bool
		restarts, readyCalls  int
	}{
		{"rollback_restore", unitRestore, false, false, 1, 1},
		{checkpointRestoreRenamed, unitRestore, true, false, 1, 1},
		{"rollback_restart", unitRestart, true, false, 1, 1},
		{checkpointRestartReturned, unitRestart, true, false, 2, 1},
		{checkpointRestartSaved, unitRestart, true, true, 1, 1},
		{"rollback_main_pid", unitPinPID, true, true, 1, 1},
		{"rollback_ready", unitReady, true, true, 1, 1},
		{"rollback_check_pid", unitCheckPID, true, true, 1, 1},
		{"rollback_health", unitWindow, true, true, 1, 1},
	} {
		t.Run(string(tc.point), func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			original := f.read(f.path)
			// Fail the forward restart for cases using the shared restart
			// checkpoints so their first occurrence is during rollback.
			_, trace := f.tracedUnit("restart:forward) exit 6;;")
			f.interruptUnitAt(tc.point)
			p := f.state().Pending
			if p == nil || p.Phase != state.BinaryRollingBack || p.RollbackStep != tc.step || p.RestartDone != tc.restartDone {
				t.Fatalf("wrong rollback journal: %+v", p)
			}
			info, err := os.Stat(f.path)
			if err != nil {
				t.Fatal(err)
			}
			f.recoverUnit(1)
			f.assertUnitRestored(original, "start_failed")
			f.assertFailedUnitRecord("8", "restart")
			after, err := os.Stat(f.path)
			if err != nil || os.SameFile(info, after) != tc.restored {
				t.Fatalf("restore replay changed the wrong inode: %v", err)
			}
			log := f.read(trace)
			if strings.Count(log, "restart rollback "+p.OpID) != tc.restarts ||
				strings.Count(log, "ready rollback "+p.OpID) != tc.readyCalls ||
				strings.Count(log, "health rollback "+p.OpID) < 2 {
				t.Fatalf("wrong hook replay: %s", log)
			}
			statePath := f.gate.Store.Path("tool")
			before := f.read(statePath)
			f.recoverUnit(0)
			if f.read(statePath) != before || f.read(trace) != log || len(f.recordLines()) != 1 {
				t.Fatal("second recover changed state, hooks or records")
			}
		})
	}
}

func TestBinaryUnitRollbackRechecksInstalledBuildOnResume(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		t.Run(fmt.Sprintf("foreign=%t", foreign), func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			original := f.read(f.path)
			_, trace := f.tracedUnit(`ready:forward) ln "$4" "$4.candidate-link" || exit 79; exit 6;;`)
			f.interruptUnitAt("rollback_restart")
			replacement := f.path + ".candidate-link"
			if foreign {
				replacement = f.path + ".foreign"
				f.write(replacement, binaryScript("v9.9.9"), 0o751)
			}
			if err := os.Rename(replacement, f.path); err != nil {
				t.Fatal(err)
			}
			if foreign {
				f.recoverUnit(3)
				f.assertStoppedUnitRollback(unitRestore, "rollback_restore")
				if strings.Contains(f.read(trace), "restart rollback ") || f.read(f.path) != binaryScript("v9.9.9") {
					t.Fatal("recovery restarted or overwrote a foreign binary")
				}
			} else {
				f.recoverUnit(1)
				f.assertUnitRestored(original, "health_failed")
				assertRollbackTrace(t, f.read(trace), f.state().LastOp.OpID, "v1.0.0", "42")
			}
		})
	}
}

func TestBinaryUnitRollbackRechecksInstalledBuildBeforeCommit(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	_, trace := f.tracedUnit("ready:forward) exit 6;;")
	f.gate.binaryCheckpoint = func(point binaryCheckpoint) {
		if point == "rollback_health" {
			replacement := f.path + ".foreign"
			f.write(replacement, binaryScript("v9.9.9"), 0o751)
			if err := os.Rename(replacement, f.path); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.follow(3, "", "")
	f.assertStoppedUnitRollback(unitRestore, "rollback_restore")
	if !strings.Contains(f.read(trace), "health rollback ") || f.read(f.path) != binaryScript("v9.9.9") {
		t.Fatal("the window did not run on the replacement or recovery overwrote a foreign binary")
	}
}

func TestBinaryUnitRollbackRecheckTimeoutKeepsJournal(t *testing.T) {
	for _, tc := range []struct {
		name           string
		resume, legacy bool
	}{
		{"final", false, false},
		{"resume_ready", true, false},
		{"legacy_ready", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			b, trace := f.tracedUnit("ready:forward) exit 6;;")
			timeout := config.Duration(6 * time.Second)
			b.Timeout = &timeout
			f.write(filepath.Join(filepath.Dir(f.path), "matchpathcon"), "#!/bin/sh\nexec sleep 30\n", 0o700)
			if tc.resume {
				f.interruptUnitAt("rollback_ready")
			}
			if tc.legacy {
				st := f.state()
				r := binaryRun{Gate: f.gate, bin: b, cur: st}
				var err error
				st.Pending.Record, err = r.binaryRecordPayload(context.Background(), st.Pending, "failure", "9", "ready")
				if err != nil {
					t.Fatal(err)
				}
				if err := f.gate.Store.SaveBinary("tool", st); err != nil {
					t.Fatal(err)
				}
			}
			var saved *state.BinaryIntent
			if tc.resume {
				saved = f.state().Pending
			}
			f.gate.binaryRecheckOpen = func(ctx context.Context, path string, dir installDirectory) (binaryFiles, error) {
				if saved == nil {
					saved = f.state().Pending
				}
				label, err := binarySELinuxLabel(ctx, path)
				return binaryFiles{path: path, dir: dir, label: label}, err
			}
			var err error
			if tc.resume {
				_, err = f.gate.RecoverBinary(t.Context(), "tool")
			} else {
				_, err = f.gate.FollowBinary(t.Context(), "tool")
			}
			if ExitCode(err) != 3 || !strings.Contains(err.Error(), "matchpathcon") {
				t.Fatalf("recheck = %v, want matchpathcon recovery error", err)
			}
			if current := f.state().Pending; saved == nil || !saved.RestartDone || saved.RollbackPID != 42 ||
				!reflect.DeepEqual(current, saved) {
				t.Fatalf("check error changed the intent: before=%+v after=%+v", saved, current)
			}
			f.gate.binaryRecheckOpen = nil
			f.recoverUnit(1)
			f.assertInstalled("v1.0.0")
			if calls := strings.Count(f.read(trace), "restart rollback "); calls != 1 {
				t.Fatalf("journaled restart ran %d times", calls)
			}
		})
	}
}

func TestBinaryUnitRollbackRejectsUnavailableHealthCursor(t *testing.T) {
	for _, removeUnit := range []bool{false, true} {
		t.Run(fmt.Sprintf("remove_unit=%t", removeUnit), func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			b, _ := f.tracedUnit("ready:forward) exit 6;;")
			f.interruptUnitAt("rollback_health")
			b.HealthWindow, b.Hooks.Health = nil, nil
			missing := "health_window"
			if removeUnit {
				b.Unit, b.Restart, b.Hooks = nil, nil, config.BinaryHooks{}
				missing = "requires unit"
			}
			if _, err := f.gate.RecoverBinary(t.Context(), "tool"); ExitCode(err) != 3 ||
				!strings.Contains(err.Error(), missing) {
				t.Fatalf("recover = %v, want missing %s", err, missing)
			}
			if p := f.state().Pending; p == nil || p.RollbackStep != unitWindow {
				t.Fatalf("saved health cursor was lost: %+v", p)
			}
		})
	}
}

func TestBinaryUnitRollbackFinalizingReplay(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	original := f.read(f.path)
	_, trace := f.tracedUnit("ready:forward) exit 6;;")
	f.interruptUnitAt(binaryCheckpoint(state.BinaryRollbackFinalizing))
	s := f.state()
	if s.Pending == nil || s.Pending.Phase != state.BinaryRollbackFinalizing || len(s.Pending.Record) == 0 ||
		s.InstalledTag != "v1.0.0" || s.Hold == nil || s.Hold.Tag != f.latest {
		t.Fatalf("finalizing state did not commit atomically: %+v", s)
	}
	if _, err := os.Stat(f.records); !os.IsNotExist(err) {
		t.Fatalf("record ran before finalizing: %v", err)
	}
	saved, log := string(s.Pending.Record), f.read(trace)
	if err := os.Remove(f.ready); err != nil {
		t.Fatal(err)
	}
	f.recoverUnit(1)
	f.assertUnitRestored(original, "health_failed")
	queue, err := filepath.Glob(filepath.Join(f.gate.recordDir("tool"), "*.json"))
	if err != nil || len(queue) != 1 || f.read(queue[0]) != saved {
		t.Fatalf("saved payload was not kept for retry: %v, %v", queue, err)
	}
	f.write(f.ready, "", 0o600)
	f.recoverUnit(0)
	f.assertFailedUnitRecord("9", "ready")
	if f.recordLines()[0] != saved || f.read(trace) != log {
		t.Fatal("finalization replay changed the payload or reran unit hooks")
	}
}

func TestBinaryUnitRollbackFinalizingDropsRecordAfterBothFail(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	f.tracedUnit("ready:forward) exit 6;;")
	f.blockUnitRecords()
	var log bytes.Buffer
	f.gate.Log = &log
	attempts := f.ready + "-attempts"
	f.write(f.run, fmt.Sprintf("#!/bin/sh\necho attempt >> %q\nexit 7\n", attempts), 0o700)
	f.interruptUnitAt(binaryCheckpoint(state.BinaryRollbackFinalizing))
	f.recoverUnit(1)
	f.assertInstalled("v1.0.0")
	if got := f.read(attempts); got != "attempt\n" || strings.Count(log.String(), "drop record for op ") != 1 {
		t.Fatalf("want one attempt and one drop message: %q, %q", got, log.String())
	}
	if err := os.Remove(f.gate.recordDir("tool")); err != nil {
		t.Fatal(err)
	}
	f.recoverUnit(0)
	if got := f.read(attempts); got != "attempt\n" {
		t.Fatalf("dropped record was attempted again: %q", got)
	}
}

func TestBinaryUnitRollbackFinalizingDeliversDuringOlderQueueRetry(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	f.tracedUnit("ready:forward) exit 6;;")
	if err := f.gate.Store.SaveBinary("tool", &state.BinaryState{}); err != nil {
		t.Fatal(err)
	}
	dir := f.gate.recordDir("tool")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f.write(filepath.Join(dir, "0123456789abcdef.json"), `{"older":true}`, 0o600)
	entered, release := f.ready+"-entered", f.ready+"-release"
	f.write(f.run, fmt.Sprintf(`#!/bin/sh
payload=$(cat)
case "$payload" in
  *'"older":true'*) touch %q; while [ ! -e %q ]; do sleep 0.02; done;;
esac
printf '%%s\n' "$payload" >> "$2"
`, entered, release), 0o700)
	wait := f.startRecordedRecovery(entered, release, 0)
	defer wait()
	f.interruptUnitAt(binaryCheckpoint(state.BinaryRollbackFinalizing))
	f.recoverUnit(1)
	f.assertInstalled("v1.0.0")
	f.assertFailedUnitRecord("9", "ready") // The older hook has not returned.
}

func TestBinaryUnitRollbackFinalizingClaimsOneRecordAttempt(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	f.tracedUnit(`ready:forward) [ "$version" != v1.1.0 ] || exit 6;;`)
	f.release("v1.2.0", binaryScript("v1.2.0"))
	f.interruptUnitAt(binaryCheckpoint(state.BinaryRollbackFinalizing))
	entered, release := f.ready+"-entered", f.ready+"-release"
	attempts := f.ready + "-attempts"
	f.write(f.run, fmt.Sprintf(`#!/bin/sh
payload=$(cat)
case "$payload" in
  *'"result":"failure"'*)
    echo attempt >> %q
    touch %q
    while [ ! -e %q ]; do sleep 0.02; done;;
esac
printf '%%s\n' "$payload" >> "$2"
`, attempts, entered, release), 0o700)
	staged, continueDeploy := make(chan struct{}), make(chan struct{})
	allowDeploy := sync.OnceFunc(func() { close(continueDeploy) })
	f.gate.binaryCheckpoint = func(point binaryCheckpoint) {
		if point == checkpointStaging {
			close(staged)
			<-continueDeploy
		}
	}
	defer allowDeploy()
	wait := f.startRecordedRecovery(entered, release, 1)
	f.recoverUnit(1) // A competing recover can clear but cannot repeat the claimed attempt.
	deployed := make(chan error, 1)
	go func() {
		_, err := f.gate.DeployBinary(t.Context(), "tool", "v1.2.0")
		deployed <- err
	}()
	select {
	case <-staged:
	case err := <-deployed:
		t.Fatalf("later deploy did not reach staging: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("later deploy did not stage while the recorder was active")
	}
	wait() // The newer deployment still owns the service lock and journal.
	allowDeploy()
	if err := <-deployed; err != nil {
		t.Fatalf("later deploy while the recorder was active: %v", err)
	}
	f.assertInstalled("v1.2.0")
	if got := f.read(attempts); got != "attempt\n" {
		t.Fatalf("wanted one failure-record attempt, got %q", got)
	}
}

func (f *releaseFixture) startRecordedRecovery(entered, release string, code int) func() {
	f.t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := f.gate.RecoverBinary(f.t.Context(), "tool")
		done <- err
	}()
	wait := sync.OnceFunc(func() {
		f.write(release, "", 0o600)
		if err := <-done; ExitCode(err) != code {
			f.t.Errorf("recorded recovery = %v, want exit %d", err, code)
		}
	})
	f.t.Cleanup(wait)
	for deadline := time.Now().Add(10 * time.Second); ; {
		if _, err := os.Stat(entered); err == nil {
			return wait
		}
		if time.Now().After(deadline) {
			f.t.Fatal("recorder never entered")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestBinaryUnitExplicitRollback(t *testing.T) {
	for _, shouldFail := range []bool{false, true} {
		t.Run(fmt.Sprintf("forward failure=%t", shouldFail), func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			b := f.unit()
			keep := 2
			b.Keep = &keep
			f.follow(0, FollowDeployed, "")
			f.latest = "v1.2.0"
			f.release(f.latest, binaryScript(f.latest))
			f.follow(0, FollowDeployed, "")
			action := ""
			if shouldFail {
				action = "ready:forward) exit 6;;"
			}
			_, trace := f.tracedUnit(action)
			code, installed, holdTag, reason := 0, "v1.1.0", "v1.2.0", "rolled_back"
			if shouldFail {
				code, installed, holdTag, reason = 1, "v1.2.0", "v1.1.0", "health_failed"
			}
			if _, err := f.gate.RollbackBinary(t.Context(), "tool"); ExitCode(err) != code {
				t.Fatalf("rollback = %v, want exit %d", err, code)
			}
			f.assertInstalled(installed)
			s := f.state()
			if s.Pending != nil || s.Hold == nil || s.Hold.Tag != holdTag || s.Hold.Reason != reason {
				t.Fatalf("wrong rollback result: pending=%+v hold=%+v", s.Pending, s.Hold)
			}
			log, id := f.read(trace), s.LastOp.OpID
			forward := "restart forward " + id + " v1.1.0 -\nready forward " + id + " v1.1.0 -\n"
			if !strings.HasPrefix(log, forward) {
				t.Fatalf("explicit rollback did not choose newest kept build: %s", log)
			}
			if shouldFail {
				assertRollbackTrace(t, log, id, installed, "42")
			} else if strings.Count(log, "health forward "+id+" v1.1.0 42") < 2 {
				t.Fatalf("missing health window: %s", log)
			}
		})
	}
}

func TestBinaryUnitParse(t *testing.T) {
	for _, output := range []string{"ActiveState=active\nMainPID=42\n", "MainPID=42\nActiveState=active\n"} {
		if got, err := parseBinaryUnit(output); err != nil || got != (binaryUnitStatus{"active", 42}) {
			t.Fatalf("parse %q = %+v, %v", output, got, err)
		}
		for _, key := range []string{"MainPID=42", "ActiveState=active"} {
			if _, err := parseBinaryUnit(output + key); err == nil {
				t.Fatalf("accepted repeated property %q", key)
			}
		}
	}
}

func TestBinaryUnitOrphanProcess(t *testing.T) {
	args := os.Args
	if len(args) >= 5 && args[len(args)-4] == "--orphan-fixture" {
		cfg, err := config.Load(args[len(args)-3])
		if err != nil {
			t.Fatal(err)
		}
		g := Gate{Cfg: cfg, Store: state.Store{Dir: cfg.StateDir}, GitHubWebBaseURL: args[len(args)-2], GitHubBaseURL: args[len(args)-1]}
		_, err = g.FollowBinary(t.Context(), "tool")
		t.Fatalf("follow returned before parent SIGKILL: %v", err)
	}
	f := newReleaseFixture(t)
	f.old()
	dir := filepath.Dir(f.path)
	hold, entered, release := filepath.Join(dir, "hold"), filepath.Join(dir, "entered"), filepath.Join(dir, "release")
	f.write(hold, fmt.Sprintf(`#!/bin/sh
: <&4 && : <&5 || exit 78
touch %q
while [ ! -f %q ]; do sleep 0.02; done
`, entered, release), 0o700)
	cfgPath := filepath.Join(dir, "binary.yaml")
	f.write(cfgPath, fmt.Sprintf(`state_dir: %q
binaries:
  - name: tool
    github: owner/repo
    asset: tool_{tag}
    require_status: [deploy-ok]
    version: ['{candidate}']
    layout: {file: %q}
    unit: {name: tool.service, scope: user}
    restart: [%q]
`, f.gate.Store.Dir, f.path, hold), 0o600)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestBinaryUnitOrphanProcess$", "--", "--orphan-fixture", cfgPath, f.gate.GitHubWebBaseURL, f.gate.GitHubBaseURL)
	var childLog bytes.Buffer
	cmd.Stdout, cmd.Stderr = &childLog, &childLog
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		f.write(release, "", 0o600)
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		if t.Failed() && childLog.Len() != 0 {
			t.Log(childLog.String())
		}
		lock, err := f.gate.Store.LockHost(true, 5*time.Second)
		if err != nil {
			t.Errorf("orphan fixture did not release host lock: %v", err)
		} else {
			_ = lock.Unlock()
		}
	}()
	for deadline := time.Now().Add(5 * time.Second); ; {
		if _, err := os.Stat(entered); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("restart never opened both descriptors")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("expected child shiftgate to be killed")
	}
	f.unit()
	f.gate.HostLockWait = time.Millisecond
	f.follow(75, "", "")
	if _, err := f.gate.RecoverBinary(t.Context(), "tool"); ExitCode(err) != 75 {
		t.Fatalf("recover while orphan holds locks = %v", err)
	}
	other := *f.gate.Cfg.Binary("tool")
	other.Name, other.Layout.File, other.Unit, other.Restart = "other", filepath.Join(dir, "other"), nil, nil
	f.gate.Cfg.Binaries = append(f.gate.Cfg.Binaries, &other)
	if _, err := f.gate.DeployBinary(t.Context(), "other", f.latest); ExitCode(err) != 75 {
		t.Fatalf("deploy of other binary while orphan holds host lock = %v", err)
	}
	f.write(release, "", 0o600)
	lock, err := f.gate.Store.LockHost(true, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = lock.Unlock()
	f.recoverUnit(1)
	f.assertInstalled("v1.0.0")
}

// Preflight runs before the host lock, so a preflight that takes that lock
// itself succeeds; the gate still runs under the host lock.
func TestBinaryPreflightBeforeHostLock(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	b := f.gate.Cfg.Binary("tool")
	dir := filepath.Dir(f.path)
	hostLock := filepath.Join(f.gate.Store.Dir, "host.lock")
	preflight, gate := filepath.Join(dir, "preflight"), filepath.Join(dir, "gate")
	// perl, not flock(1): macOS runners have no flock command.
	tryLock := fmt.Sprintf(`perl -MFcntl=:flock -e 'open(my $f, ">>", $ARGV[0]) or exit 2; exit(flock($f, LOCK_EX|LOCK_NB) ? 0 : 1)' %q`, hostLock)
	f.write(preflight, "#!/bin/sh\nexec "+tryLock+"\n", 0o700)
	f.write(gate, "#!/bin/sh\nif "+tryLock+"; then exit 90; fi\n", 0o700)
	b.Hooks.Preflight = [][]string{{preflight}}
	b.Hooks.Gate = []string{gate}
	f.follow(0, FollowDeployed, "")
	f.assertInstalled("v1.1.0")
}

// A preflight that finds the host lock busy waits: a follow tick returns
// waiting with no hold and no staged files, the installed binary is unchanged,
// and a later tick installs once contention clears. An explicit deploy exits 75.
func TestBinaryPreflightLockBusyWaits(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	b := f.gate.Cfg.Binary("tool")
	busy := filepath.Join(filepath.Dir(f.path), "busy")
	f.write(busy, "", 0o600)
	b.Hooks.Preflight = [][]string{{"/bin/sh", "-c", fmt.Sprintf("[ -e %q ] || exit 0; rm -f %q; exit 75", busy, busy)}}
	f.follow(0, FollowWaiting, "preflight")
	f.assertInstalled("v1.0.0")
	if s := f.state(); s.Hold != nil {
		t.Fatalf("busy preflight wrote a hold: %+v", s.Hold)
	}
	staged, err := filepath.Glob(filepath.Join(filepath.Dir(f.path), config.BinaryWorkPrefix(f.path)+"*"))
	if err != nil || len(staged) != 0 {
		t.Fatalf("staging files remain: %v, %v", staged, err)
	}
	f.follow(0, FollowDeployed, "")
	f.assertInstalled("v1.1.0")
	f.write(busy, "", 0o600)
	f.latest = "v1.2.0"
	f.release(f.latest, binaryScript(f.latest))
	if _, err := f.gate.DeployBinary(t.Context(), "tool", "v1.2.0"); ExitCode(err) != 75 {
		t.Fatalf("explicit deploy while preflight is busy = %v, want exit 75", err)
	}
}
