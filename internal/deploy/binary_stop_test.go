package deploy

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mgh3326/shiftgate/internal/config"
	"github.com/mgh3326/shiftgate/internal/state"
)

// splitUnit gives the fixture's binary a unit with stop and start commands.
// One shell script plays every command: it appends "name phase op_id version
// arg" to the trace, where version is what the installed path prints, then
// runs the first matching action and finally its default effect on the fake
// unit (stop: inactive with no PID, start: active with PID 42).
func (f *releaseFixture) splitUnit(actions string, beforeStart int) (b *config.Binary, trace string) {
	b = f.unit()
	dir := filepath.Dir(f.path)
	unit, pid := filepath.Join(dir, "unit-state"), filepath.Join(dir, "pid")
	f.write(unit, "active", 0o600)
	f.write(filepath.Join(dir, "systemctl"), fmt.Sprintf(`#!/bin/sh
[ "$*" = '--user show tool.service -p ActiveState -p MainPID' ] || exit 98
printf 'MainPID=%%s\nActiveState=%%s\n' "$(cat %q)" "$(cat %q)"
`, pid, unit), 0o700)
	trace, hook := f.ready+"-trace", f.ready+"-hook"
	f.write(hook, fmt.Sprintf(`#!/bin/sh
: <&4 && : <&5 || exit 78
STATE=%q
PIDF=%q
version=$("$4") || exit 79
printf '%%s %%s %%s %%s %%s\n' "$1" "$2" "$3" "$version" "$5" >> %q
case "$1:$2" in
%s
esac
case "$1" in
stop) echo inactive > "$STATE"; echo 0 > "$PIDF";;
start) echo active > "$STATE"; echo 42 > "$PIDF";;
esac
`, unit, pid, trace, actions), 0o700)
	command := func(name, arg string) []string {
		return []string{hook, name, "{phase}", "{op_id}", "{path}", arg}
	}
	b.Restart = nil
	b.Stop, b.Start = command("stop", "-"), command("start", "-")
	for i := range beforeStart {
		b.Hooks.BeforeStart = append(b.Hooks.BeforeStart, command("before_start", fmt.Sprintf("b%d", i+1)))
	}
	b.Hooks.Gate = command("gate", "-")
	b.Hooks.Ready = command("ready", "-")
	b.Hooks.Health = command("health", "{pid}")
	b.HealthWindow = &config.BinaryHealthWindow{Duration: config.Duration(40 * time.Millisecond), Interval: config.Duration(20 * time.Millisecond)}
	return b, trace
}

// steps returns the trace lines as "name phase version arg", after checking
// that every line belongs to operation opID.
func (f *releaseFixture) steps(trace, opID string) []string {
	f.t.Helper()
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(f.read(trace)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 5 || fields[2] != opID {
			f.t.Fatalf("unexpected hook invocation %q for op %s", line, opID)
		}
		out = append(out, strings.Join([]string{fields[0], fields[1], fields[3], fields[4]}, " "))
	}
	return out
}

// assertSteps compares the trace with want, ignoring repeated health samples.
func (f *releaseFixture) assertSteps(trace, opID string, want ...string) {
	f.t.Helper()
	var got []string
	for _, step := range f.steps(trace, opID) {
		if strings.HasPrefix(step, "health ") && len(got) > 0 && got[len(got)-1] == step {
			continue
		}
		got = append(got, step)
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		f.t.Fatalf("hook steps:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func (f *releaseFixture) assertNoWorkFiles() {
	f.t.Helper()
	left, err := filepath.Glob(filepath.Join(filepath.Dir(f.path), config.BinaryWorkPrefix(f.path)+"*"))
	if err != nil || len(left) != 0 {
		f.t.Fatalf("operation files remain: %v, %v", left, err)
	}
}

func (f *releaseFixture) opID() string {
	f.t.Helper()
	if p := f.state().Pending; p != nil {
		return p.OpID
	}
	return f.state().LastOp.OpID
}

// crashInRollbackAt interrupts the first time the checkpoint is reached while
// the intent is rolling back, so a forward visit of the same checkpoint passes.
func (f *releaseFixture) crashInRollbackAt(point binaryCheckpoint) {
	f.t.Helper()
	f.gate.binaryCheckpoint = func(got binaryCheckpoint) {
		if p := f.state().Pending; got == point && p != nil && p.Phase == state.BinaryRollingBack {
			panic(got)
		}
	}
	func() {
		defer func() {
			if got := recover(); got != point {
				f.t.Fatalf("expected a rollback interruption at %s, got %v", point, got)
			}
		}()
		f.gate.FollowBinary(f.t.Context(), "tool")
	}()
	f.gate.binaryCheckpoint = nil
}

var stopLayouts = []string{"file", "symlink"}

// newLayoutFixture installs v1.0.0 as a plain file or behind a symlink.
func newLayoutFixture(t *testing.T, layout string) *releaseFixture {
	t.Helper()
	if layout == "symlink" {
		return newSymlinkFixture(t)
	}
	f := newReleaseFixture(t)
	f.old()
	return f
}

// S1: gate, stop, before_start (saw {op_id} and {phase}=forward), switch,
// start, ready, window.
func TestBinaryStopStartDeployment(t *testing.T) {
	for _, layout := range stopLayouts {
		t.Run(layout, func(t *testing.T) {
			f := newLayoutFixture(t, layout)
			_, trace := f.splitUnit("", 2)
			f.follow(0, FollowDeployed, "")
			f.assertInstalled("v1.1.0")
			id := f.state().LastOp.OpID
			f.assertSteps(trace, id,
				"gate forward v1.0.0 -", "gate forward v1.0.0 -",
				"stop forward v1.0.0 -",
				"before_start forward v1.0.0 b1", "before_start forward v1.0.0 b2",
				"start forward v1.1.0 -", "ready forward v1.1.0 -", "health forward v1.1.0 42")
			if got := f.read(filepath.Join(filepath.Dir(f.path), "unit-state")); got != "active\n" {
				t.Fatalf("unit state = %q", got)
			}
			records := f.recordLines()
			if len(records) != 1 {
				t.Fatalf("records: %q", records)
			}
			f.assertRecord(records[0], "success", "v1.1.0", f.previousRefFor(layout))
		})
	}
}

// hk 9618: the early gate check and the authoritative check before the stop
// see {gate_phase} early and locked.
func TestBinaryStopGatePhase(t *testing.T) {
	f := newLayoutFixture(t, stopLayouts[0])
	b, trace := f.splitUnit("", 0)
	b.Hooks.Gate[len(b.Hooks.Gate)-1] = "{gate_phase}"
	f.follow(0, FollowDeployed, "")
	f.assertInstalled("v1.1.0")
	f.assertSteps(trace, f.state().LastOp.OpID,
		"gate forward v1.0.0 early", "gate forward v1.0.0 locked",
		"stop forward v1.0.0 -", "start forward v1.1.0 -", "ready forward v1.1.0 -", "health forward v1.1.0 42")
}

func (f *releaseFixture) previousRefFor(layout string) any {
	if layout == "symlink" {
		return "local:" + oldLinkTarget + "@sha256:" + testSum(f.assets["v1.0.0"])
	}
	return f.previousRef("v1.0.0")
}

// The gate runs before the stop and not again after it: a gate that fails once
// the service is down would strand it.
func TestBinaryStopStartGateRunsBeforeStop(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	b, trace := f.splitUnit("", 1)
	flag := filepath.Join(filepath.Dir(f.path), "gate-seen")
	b.Hooks.Gate = []string{"/bin/sh", "-c", fmt.Sprintf(`if [ -f %q ]; then [ "$(cat %q)" = active ] || exit 9; exit 3; fi; touch %q`, flag, filepath.Join(filepath.Dir(f.path), "unit-state"), flag)}
	f.follow(0, FollowWaiting, "gate")
	f.assertInstalled("v1.0.0")
	if _, err := os.Stat(trace); !os.IsNotExist(err) {
		t.Fatalf("a refused gate must not stop or run hooks: %v", err)
	}
	f.assertNoWorkFiles()
}

// S2: stop fails, or the unit is not inactive after it.
func TestBinaryStopStartStopFailure(t *testing.T) {
	for _, tc := range []struct {
		name, actions string
		want          []string
	}{
		{"stop rc", `stop:forward) echo inactive > "$STATE"; echo 0 > "$PIDF"; exit 6;;`,
			[]string{"start rollback v1.0.0 -", "ready rollback v1.0.0 -", "health rollback v1.0.0 42"}},
		{"unit still active", `stop:forward) exit 0;;`, // the unit never went down, so it needs no start
			[]string{"ready rollback v1.0.0 -", "health rollback v1.0.0 42"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			original := f.read(f.path)
			_, trace := f.splitUnit(tc.actions, 1)
			f.follow(1, "", "")
			f.assertUnitRestored(original, "stop_failed")
			f.assertNoWorkFiles()
			f.assertFailedUnitRecord("8", "stop")
			f.assertSteps(trace, f.opID(), append([]string{"gate forward v1.0.0 -", "gate forward v1.0.0 -", "stop forward v1.0.0 -"}, tc.want...)...)
		})
	}
	t.Run("verification fails", func(t *testing.T) {
		f := newReleaseFixture(t)
		f.old()
		f.splitUnit(`stop:forward) exit 6;; ready:rollback) exit 6;;`, 1)
		f.follow(3, "", "")
		s := f.state()
		if s.Pending == nil || s.Pending.Phase != state.BinaryRollingBack || s.Pending.RollbackStep != unitReady ||
			s.Hold == nil || s.Hold.Reason != "stop_failed" {
			t.Fatalf("exit 3 must keep the intent: pending=%+v hold=%+v", s.Pending, s.Hold)
		}
		f.assertFailedUnitRecord("8", "stop")
		f.assertFailedUnitRecord("rollback_health", unitReady)
	})
}

// S3: a before_start fails after the stop and before the switch.
func TestBinaryStopStartBeforeStartFailure(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	original := f.read(f.path)
	info, err := os.Stat(f.path)
	if err != nil {
		t.Fatal(err)
	}
	_, trace := f.splitUnit(`before_start:forward) [ "$5" != b2 ] || exit 6;;`, 2)
	f.follow(1, "", "")
	f.assertUnitRestored(original, "before_start_failed")
	if now, err := os.Stat(f.path); err != nil || !os.SameFile(info, now) {
		t.Fatalf("nothing may be switched: %v", err)
	}
	f.assertNoWorkFiles()
	f.assertFailedUnitRecord("8", "before_start")
	// The unchanged build starts without running before_start again.
	f.assertSteps(trace, f.opID(),
		"gate forward v1.0.0 -", "gate forward v1.0.0 -", "stop forward v1.0.0 -",
		"before_start forward v1.0.0 b1", "before_start forward v1.0.0 b2",
		"start rollback v1.0.0 -", "ready rollback v1.0.0 -", "health rollback v1.0.0 42")

	t.Run("verification fails", func(t *testing.T) {
		f := newReleaseFixture(t)
		f.old()
		f.splitUnit(`before_start:forward|ready:rollback) exit 6;;`, 1)
		f.follow(3, "", "")
		s := f.state()
		if s.Pending == nil || s.Pending.Phase != state.BinaryRollingBack || s.Hold == nil || s.Hold.Reason != "before_start_failed" {
			t.Fatalf("exit 3 must keep the intent: pending=%+v hold=%+v", s.Pending, s.Hold)
		}
		f.assertFailedUnitRecord("8", "before_start")
	})
}

// S4: the start fails after the switch, or step 9 fails.
func TestBinaryStopStartRollsBackAfterSwitch(t *testing.T) {
	for _, tc := range []struct {
		name, actions, hold, step, failed string
		stops                             bool
	}{
		{"start fails and leaves the unit active", `start:forward) echo active > "$STATE"; echo 42 > "$PIDF"; exit 6;;`, "start_failed", "8", "start", true},
		{"start fails and leaves the unit down", `start:forward) exit 6;;`, "start_failed", "8", "start", false},
		{"step 9 fails", `ready:forward) exit 6;;`, "health_failed", "9", "ready", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, layout := range stopLayouts {
				f := newLayoutFixture(t, layout)
				original := f.read(f.path)
				_, trace := f.splitUnit(tc.actions, 2)
				f.follow(1, "", "")
				f.assertUnitRestored(original, tc.hold)
				f.assertNoWorkFiles()
				f.assertFailedUnitRecord(tc.step, tc.failed)
				want := []string{"gate forward v1.0.0 -", "gate forward v1.0.0 -", "stop forward v1.0.0 -",
					"before_start forward v1.0.0 b1", "before_start forward v1.0.0 b2", "start forward v1.1.0 -"}
				if tc.step == "9" {
					want = append(want, "ready forward v1.1.0 -")
				}
				if tc.stops {
					want = append(want, "stop rollback v1.1.0 -")
				}
				want = append(want, "before_start rollback v1.0.0 b1", "before_start rollback v1.0.0 b2",
					"start rollback v1.0.0 -", "ready rollback v1.0.0 -", "health rollback v1.0.0 42")
				f.assertSteps(trace, f.opID(), want...)
				if layout == "symlink" {
					assertLinkTarget(t, f.path, oldLinkTarget)
				}
			}
		})
	}
	t.Run("rollback before_start fails", func(t *testing.T) {
		f := newReleaseFixture(t)
		f.old()
		f.splitUnit(`start:forward|before_start:rollback) exit 6;;`, 1)
		f.follow(3, "", "")
		s := f.state()
		if s.Pending == nil || s.Pending.RollbackStep != unitBeforeStart || s.Hold == nil || s.Hold.Reason != "start_failed" {
			t.Fatalf("exit 3 must keep the intent at before_start: pending=%+v hold=%+v", s.Pending, s.Hold)
		}
		f.assertFailedUnitRecord("rollback_before_start", unitBeforeStart)
	})
}

// S5: a crash before the switch, after the stop was journaled.
func TestBinaryStopStartRecoverBeforeSwitch(t *testing.T) {
	for _, tc := range []struct {
		point binaryCheckpoint
		stop  state.BinaryStop
		done  int
		want  []string
	}{
		// The stop never ran, so the unit is still up and is only verified.
		{checkpointStopping, state.BinaryStopping, 0, []string{"ready rollback v1.0.0 -", "health rollback v1.0.0 42"}},
		{checkpointStopped, state.BinaryStopped, 0, []string{"start rollback v1.0.0 -", "ready rollback v1.0.0 -", "health rollback v1.0.0 42"}},
		// A journaled before_start is not replayed: the unchanged build starts.
		{checkpointBeforeStartSaved, state.BinaryStopped, 1, []string{"start rollback v1.0.0 -", "ready rollback v1.0.0 -", "health rollback v1.0.0 42"}},
	} {
		for _, layout := range stopLayouts {
			t.Run(string(tc.point)+"/"+layout, func(t *testing.T) {
				f := newLayoutFixture(t, layout)
				original := f.read(f.path)
				_, trace := f.splitUnit("", 1)
				f.interruptUnitAt(tc.point)
				p := f.state().Pending
				if p == nil || p.Stop != tc.stop || p.BeforeStartDone != tc.done || p.SwitchComplete {
					t.Fatalf("wrong journal: %+v", p)
				}
				f.follow(3, "", "")
				f.recoverUnit(1)
				f.assertUnitRestored(original, "interrupted")
				f.assertNoWorkFiles()
				f.assertFailedUnitRecord("8", "interrupted")
				forward := []string{"gate forward v1.0.0 -", "gate forward v1.0.0 -"}
				if tc.point != checkpointStopping {
					forward = append(forward, "stop forward v1.0.0 -")
				}
				if tc.done > 0 {
					forward = append(forward, "before_start forward v1.0.0 b1")
				}
				f.assertSteps(trace, p.OpID, append(forward, tc.want...)...)
				if layout == "symlink" {
					assertLinkTarget(t, f.path, oldLinkTarget)
				}
			})
		}
	}
	t.Run("verification fails", func(t *testing.T) {
		f := newReleaseFixture(t)
		f.old()
		f.splitUnit(`ready:rollback) exit 6;;`, 1)
		f.interruptUnitAt(checkpointStopped)
		f.recoverUnit(3)
		s := f.state()
		if s.Pending == nil || s.Pending.Phase != state.BinaryRollingBack || s.Pending.RollbackStep != unitReady ||
			s.Hold == nil || s.Hold.Reason != "interrupted" {
			t.Fatalf("exit 3 must keep the intent: pending=%+v hold=%+v", s.Pending, s.Hold)
		}
	})
}

// S6: a crash at or after the switch recovers as S4.
func TestBinaryStopStartRecoverAfterSwitch(t *testing.T) {
	forward := []string{"gate forward v1.0.0 -", "gate forward v1.0.0 -", "stop forward v1.0.0 -", "before_start forward v1.0.0 b1"}
	started := append(forward[:4:4], "start forward v1.1.0 -")
	rollback := []string{"before_start rollback v1.0.0 b1", "start rollback v1.0.0 -", "ready rollback v1.0.0 -", "health rollback v1.0.0 42"}
	running := append([]string{"stop rollback v1.1.0 -"}, rollback...)
	for _, tc := range []struct {
		point            binaryCheckpoint
		hold, step, name string
		want             []string
	}{
		// Crashed right after the rename: the unit is still down, so no stop.
		{checkpointSwitched, "start_failed", "8", "switch", append(forward[:4:4], rollback...)},
		// The start returned, so the new build runs and the rollback stops it.
		{checkpointRestartReturned, "start_failed", "8", "start", append(started[:5:5], running...)},
		{checkpointVerifying, "health_failed", "9", "verifying", append(started[:5:5], running...)},
	} {
		for _, layout := range stopLayouts {
			t.Run(string(tc.point)+"/"+layout, func(t *testing.T) {
				f := newLayoutFixture(t, layout)
				original := f.read(f.path)
				_, trace := f.splitUnit("", 1)
				f.interruptUnitAt(tc.point)
				opID := f.state().Pending.OpID
				f.follow(3, "", "")
				f.recoverUnit(1)
				f.assertUnitRestored(original, tc.hold)
				f.assertNoWorkFiles()
				f.assertFailedUnitRecord(tc.step, tc.name)
				f.assertSteps(trace, opID, tc.want...)
				if layout == "symlink" {
					assertLinkTarget(t, f.path, oldLinkTarget)
				}
			})
		}
	}
}

// S7: a before_start whose rc 0 was journaled does not run again on replay;
// one whose rc 0 was not journaled runs again with the same op_id.
func TestBinaryStopStartBeforeStartReplay(t *testing.T) {
	for _, tc := range []struct {
		point binaryCheckpoint
		done  int
		runs  string // how often rollback ran b1 and b2
	}{
		{checkpointBeforeStartSaved, 1, "b1:1 b2:1"},
		{checkpointBeforeStartReturned, 0, "b1:2 b2:1"},
	} {
		t.Run(string(tc.point), func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			original := f.read(f.path)
			_, trace := f.splitUnit(`start:forward) exit 6;;`, 2)
			f.crashInRollbackAt(tc.point)
			p := f.state().Pending
			if p == nil || p.Phase != state.BinaryRollingBack || p.RollbackStep != unitBeforeStart || p.BeforeStartDone != tc.done {
				t.Fatalf("wrong rollback journal: %+v", p)
			}
			f.recoverUnit(1)
			f.assertUnitRestored(original, "start_failed")
			var got []string
			for _, b := range []string{"b1", "b2"} {
				got = append(got, fmt.Sprintf("%s:%d", b, strings.Count(f.read(trace), "before_start rollback "+p.OpID+" v1.0.0 "+b+"\n")))
			}
			if strings.Join(got, " ") != tc.runs {
				t.Fatalf("rollback before_start runs = %v, want %s (same op_id %s)", got, tc.runs, p.OpID)
			}
			if lines := f.recordLines(); len(lines) != 1 {
				t.Fatalf("recover must not add records: %q", lines)
			}
		})
	}
}

// A reboot between two rollback steps can bring the unit back up. Restore and
// before_start need it down, so a replay stops it again before either runs.
func TestBinaryStopStartRollbackReplayStopsRebootedUnit(t *testing.T) {
	for _, tc := range []struct {
		point   binaryCheckpoint
		version string // what the installed path prints when the replayed stop runs
	}{
		{"rollback_restore", "v1.1.0"},
		{"rollback_before_start", "v1.0.0"},
	} {
		t.Run(string(tc.point), func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			original := f.read(f.path)
			_, trace := f.splitUnit(`start:forward) echo active > "$STATE"; echo 42 > "$PIDF"; exit 6;;`, 1)
			f.crashInRollbackAt(tc.point)
			opID := f.state().Pending.OpID
			dir := filepath.Dir(f.path)
			f.write(filepath.Join(dir, "unit-state"), "active", 0o600)
			f.write(filepath.Join(dir, "pid"), "42", 0o600)
			f.recoverUnit(1)
			f.assertUnitRestored(original, "start_failed")
			f.assertSteps(trace, opID,
				"gate forward v1.0.0 -", "gate forward v1.0.0 -", "stop forward v1.0.0 -",
				"before_start forward v1.0.0 b1", "start forward v1.1.0 -", "stop rollback v1.1.0 -",
				"stop rollback "+tc.version+" -", "before_start rollback v1.0.0 b1",
				"start rollback v1.0.0 -", "ready rollback v1.0.0 -", "health rollback v1.0.0 42")
		})
	}
}

// A failed unit has no process, so it counts as stopped: a crashed service can
// be deployed over, and a build that exits non-zero on SIGTERM can be stopped.
func TestBinaryStopStartTreatsFailedUnitAsStopped(t *testing.T) {
	t.Run("deploy over a crashed unit", func(t *testing.T) {
		f := newReleaseFixture(t)
		f.old()
		_, trace := f.splitUnit(`stop:forward) exit 0;;`, 1) // stop leaves a failed unit failed
		dir := filepath.Dir(f.path)
		f.write(filepath.Join(dir, "unit-state"), "failed", 0o600)
		f.write(filepath.Join(dir, "pid"), "0", 0o600)
		f.follow(0, FollowDeployed, "")
		f.assertInstalled("v1.1.0")
		f.assertSteps(trace, f.opID(),
			"gate forward v1.0.0 -", "gate forward v1.0.0 -", "stop forward v1.0.0 -",
			"before_start forward v1.0.0 b1", "start forward v1.1.0 -", "ready forward v1.1.0 -", "health forward v1.1.0 42")
	})
	// A main process left behind is not stopped, whatever systemd calls the unit.
	for _, state := range []string{"failed", "inactive"} {
		t.Run(state+" with a main PID is stop_failed", func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			original := f.read(f.path)
			f.splitUnit(fmt.Sprintf(`stop:forward) echo %s > "$STATE"; echo 42 > "$PIDF"; exit 0;;`, state), 1)
			f.follow(1, "", "")
			f.assertUnitRestored(original, "stop_failed")
			f.assertFailedUnitRecord("8", "stop")
		})
	}
	t.Run("rollback stops a build that ends failed", func(t *testing.T) {
		f := newReleaseFixture(t)
		f.old()
		original := f.read(f.path)
		f.splitUnit(`ready:forward) exit 6;; stop:rollback) echo failed > "$STATE"; echo 0 > "$PIDF"; exit 0;;`, 1)
		f.follow(1, "", "")
		f.assertUnitRestored(original, "health_failed")
	})
}

// driftingDirectory reports another directory's identity once drifted, as an
// install directory that was replaced during the run.
type driftingDirectory struct {
	installDirectory
	drifted *bool
}

func (d driftingDirectory) Stat() (os.FileInfo, error) {
	if *d.drifted {
		return os.Stat(os.TempDir())
	}
	return d.installDirectory.Stat()
}

// Filesystem contract A: an install directory that changed during the run is
// not the release's fault, so it sets no hold, also after the unit was stopped.
func TestBinaryStopStartInstallDirChangeAfterStopSetsNoHold(t *testing.T) {
	f := newReleaseFixture(t)
	f.old()
	_, trace := f.splitUnit("", 1)
	drifted := false
	f.gate.binaryOpenDir = func(path string) (installDirectory, error) {
		dir, err := openInstallDirectory(path)
		if err != nil {
			return nil, err
		}
		return driftingDirectory{installDirectory: dir, drifted: &drifted}, nil
	}
	f.gate.binaryCheckpoint = func(point binaryCheckpoint) {
		if point == checkpointStopped {
			drifted = true
		}
	}
	f.follow(1, "", "")
	if s := f.state(); s.Pending != nil || s.Hold != nil || s.InstalledTag != "v1.0.0" {
		t.Fatalf("an install directory change must clear the intent and set no hold: %+v", s)
	}
	f.assertNoWorkFiles()
	f.assertSteps(trace, f.opID(),
		"gate forward v1.0.0 -", "gate forward v1.0.0 -", "stop forward v1.0.0 -",
		"before_start forward v1.0.0 b1",
		"start rollback v1.0.0 -", "ready rollback v1.0.0 -", "health rollback v1.0.0 42")
}
