package deploy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mgh3326/shiftgate/internal/config"
	"github.com/mgh3326/shiftgate/internal/state"
)

type unitFixture struct {
	*releaseFixture
	dir   string
	calls string
	log   bytes.Buffer
}

func newUnitFixture(t *testing.T) *unitFixture {
	t.Helper()
	f := newReleaseFixture(t)
	f.old()
	dir := filepath.Dir(f.path)
	u := &unitFixture{releaseFixture: f, dir: dir, calls: filepath.Join(dir, "calls")}
	u.flag("pid", "400")
	u.flag("invocation", "400")
	u.flag("calls", "")
	u.flag("scope", "user")
	systemctl := filepath.Join(dir, "systemctl")
	f.write(systemctl, fmt.Sprintf(`#!/bin/sh
set -eu
dir=%q
if [ "$(cat "$dir/scope")" = user ]; then
	[ "$1" = --user ]
	shift
fi
if [ "$*" = "show tool.service -p InvocationID --all" ]; then
	if [ -f "$dir/no-invocation-id" ]; then exit 0; fi
	printf 'InvocationID=%%032x\n' "$(cat "$dir/invocation")"
	exit
fi
[ "$*" = "show tool.service -p ActiveState -p MainPID" ]
pid=$(cat "$dir/pid")
if [ -f "$dir/pid-not-yet" ]; then
	rm "$dir/pid-not-yet"
	pid=0
fi
printf 'show|%%s\n' "$pid" >> "$dir/calls"
if [ -f "$dir/pid-first" ]; then
	printf 'MainPID=%%s\nActiveState=active\n' "$pid"
else
	printf 'ActiveState=active\nMainPID=%%s\n' "$pid"
fi
`, dir), 0o700)
	hook := filepath.Join(dir, "hook")
	f.write(hook, fmt.Sprintf(`#!/bin/sh
set -eu
dir=%q
name=$1 phase=$2 op=$3 candidate=$4 installed=$5
shift 5
printf '%%s|%%s|%%s|%%s|%%s|%%s|%%s|%%s|%%s\n' "$name" "$phase" "$op" "$candidate" "$installed" "$1" "$2" "$3" "$4" >> "$dir/calls"
shift 4
echo hook-stdout-private
echo hook-stderr-private >&2
case "$name" in
	preflight)
		[ -x "$candidate" ]
		[ "$("$installed")" = v1.0.0 ]
		if [ -f "$dir/preflight-rc" ]; then exit "$(cat "$dir/preflight-rc")"; fi ;;
	gate)
		[ "$("$installed")" = v1.0.0 ]
		if [ -f "$dir/gate-early" ]; then exit "$(cat "$dir/gate-early")"; fi
		if [ -f "$dir/gate-late" ]; then
			for file in "$dir"/.*.stage; do
				if [ -f "$file" ]; then exit "$(cat "$dir/gate-late")"; fi
			done
		fi ;;
	restart)
		case "$phase" in
			forward) [ "$("$installed")" = v1.1.0 ] ;;
			rollback) [ "$("$installed")" = v1.0.0 ] ;;
		esac
		if [ -f "$dir/restart-$phase" ]; then exit "$(cat "$dir/restart-$phase")"; fi
		echo "$(( $(cat "$dir/invocation") + 1 ))" > "$dir/invocation"
		echo "$(( $(cat "$dir/pid") + 1 ))" > "$dir/pid"
		if [ -f "$dir/delay-pid" ]; then touch "$dir/pid-not-yet"; fi ;;
	ready)
		[ "$1" = tool.service ]
		if [ -f "$dir/ready-$phase" ]; then exit "$(cat "$dir/ready-$phase")"; fi ;;
	after_ready)
		exit 7 ;;
	health)
		[ "$1" = "$(cat "$dir/pid")" ]
		printf 'checked|%%s|%%s\n' "$phase" "$1" >> "$dir/calls"
		if [ -f "$dir/slow-health" ] && [ "$phase" = forward ]; then exec /bin/sleep 60; fi
		if [ -f "$dir/change-pid" ] && [ "$phase" = forward ]; then
			echo 499 > "$dir/pid"
		fi ;;
esac
`, dir), 0o700)
	argv := func(name string, extra ...string) []string {
		return append([]string{hook, name, "{phase}", "{op_id}", "{candidate}", "{path}", "{tag}", "{previous_tag}", "{sha8}", "{sha12}"}, extra...)
	}
	bin := f.gate.Cfg.Binary("tool")
	bin.Unit = &config.BinaryUnit{Name: "tool.service", Scope: "user"}
	bin.Restart = argv("restart")
	bin.Hooks = config.BinaryHooks{
		Preflight: [][]string{argv("preflight")},
		Gate:      argv("gate"), Ready: argv("ready", "{unit}"), AfterReady: argv("after_ready"),
	}
	f.gate.Systemctl = systemctl
	f.gate.Poll = 5 * time.Millisecond
	f.gate.Log = &u.log
	return u
}

func (u *unitFixture) flag(name, content string) {
	u.write(filepath.Join(u.dir, name), content, 0o600)
}

func (u *unitFixture) enableHealth() {
	bin := u.gate.Cfg.Binary("tool")
	argv := slices.Clone(bin.Restart)
	argv[1] = "health"
	bin.Hooks.Health = append(argv, "{pid}")
	bin.HealthWindow = &config.BinaryHealthWindow{Duration: config.Duration(10 * time.Second), Interval: config.Duration(time.Second)}
}

func (u *unitFixture) assertHooks(opID string, want ...string) {
	u.t.Helper()
	var got []string
	for line := range strings.SplitSeq(strings.TrimSpace(u.read(u.calls)), "\n") {
		parts := strings.Split(line, "|")
		if len(parts) == 0 || parts[0] == "show" || parts[0] == "checked" {
			continue
		}
		if len(parts) != 9 || parts[2] != opID || parts[3] != filepath.Join(u.gate.Store.Dir, "tool", "dl", u.latest, "tool_"+u.latest) ||
			parts[4] != u.path || parts[5] != u.latest || parts[6] != "v1.0.0" ||
			parts[7] != testCommit[:8] || parts[8] != testCommit[:12] {
			u.t.Fatalf("wrong placeholder expansion in %q (op %s)", line, opID)
		}
		if parts[0] != "health" {
			got = append(got, parts[0]+"/"+parts[1])
		}
	}
	if !slices.Equal(got, want) {
		u.t.Fatalf("hooks = %v, want %v", got, want)
	}
}

func (u *unitFixture) assertUnitRecord(result, step, name string) string {
	u.t.Helper()
	lines := u.recordLines()
	if len(lines) != 1 {
		u.t.Fatalf("want one record, got %q", lines)
	}
	u.assertRecord(lines[0], result, u.latest, u.previousRef("v1.0.0"))
	var record deployRecord
	if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
		u.t.Fatal(err)
	}
	if step == "" {
		if record.FailedStep != nil || record.FailedStepName != nil {
			u.t.Fatalf("success has failed fields: %s", lines[0])
		}
	} else if record.FailedStep == nil || *record.FailedStep != step || record.FailedStepName == nil || *record.FailedStepName != name {
		u.t.Fatalf("record = %s, want step %s (%s)", lines[0], step, name)
	}
	return strings.TrimPrefix(record.Source, "shiftgate follow op ")
}

func TestBinaryUnitFollow(t *testing.T) {
	t.Parallel()
	u := newUnitFixture(t)
	u.flag("delay-pid", "")
	u.flag("pid-first", "")
	u.enableHealth()
	start := time.Now()
	u.follow(0, FollowDeployed, "")
	if time.Since(start) < 10*time.Second {
		t.Fatal("follow completed before the health window elapsed")
	}
	u.assertInstalled(u.latest)
	id := u.assertUnitRecord("success", "", "")
	u.assertHooks(id, "preflight/forward", "gate/forward", "gate/forward", "restart/forward", "ready/forward", "after_ready/forward")
	calls := u.read(u.calls)
	if !strings.Contains(calls, "show|0\nshow|401\nready|forward") || strings.Count(calls, "checked|forward|401\n") < 2 ||
		strings.Index(calls, "after_ready|forward") > strings.Index(calls, "health|forward") {
		t.Fatalf("missing delayed PID or repeated health: %s", calls)
	}
	if log := u.log.String(); !strings.Contains(log, "hook after_ready: rc 7") ||
		strings.Contains(log, "hook-stdout-private") || strings.Contains(log, "hook-stderr-private") {
		t.Fatalf("unexpected hook log: %q", log)
	}
}

func TestBinaryUnitPreflightFailure(t *testing.T) {
	u := newUnitFixture(t)
	u.flag("preflight-rc", "5")
	u.follow(1, "", "")
	u.assertInstalled("v1.0.0")
	s := u.state()
	if s.Hold == nil || s.Hold.Reason != "preflight_failed" {
		t.Fatalf("hold = %+v", s.Hold)
	}
	id := u.assertUnitRecord("failure", "5", "preflight")
	u.assertHooks(id, "preflight/forward")
	if _, err := os.Stat(u.keptPath("v1.0.0")); !os.IsNotExist(err) {
		t.Fatalf("preflight created a kept copy: %v", err)
	}
}

func TestBinaryUnitGateRefusal(t *testing.T) {
	for _, tc := range []struct {
		name, point, rc string
		code, calls     int
	}{
		{"early wait", "gate-early", "3", 0, 1},
		{"authoritative wait", "gate-late", "3", 0, 2},
		{"early refusal", "gate-early", "1", 1, 1},
		{"authoritative refusal", "gate-late", "1", 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newUnitFixture(t)
			u.flag(tc.point, tc.rc)
			var staged int
			u.gate.binaryCheckpoint = func(point binaryCheckpoint) {
				if point == checkpointStageCreated {
					staged++
				}
			}
			u.follow(tc.code, FollowWaiting, "gate")
			u.assertInstalled("v1.0.0")
			if s := u.state(); s.Hold != nil || s.LastOp != nil || len(s.Kept) != 0 {
				t.Fatalf("gate changed state: %+v", s)
			}
			if staged != tc.calls-1 || strings.Count(u.read(u.calls), "gate|forward|") != tc.calls {
				t.Fatalf("staged=%d calls=%q", staged, u.read(u.calls))
			}
			if got, err := filepath.Glob(filepath.Join(u.dir, config.BinaryWorkPrefix(u.path)+"*")); err != nil || len(got) != 0 {
				t.Fatalf("private stage files remain: %v, %v", got, err)
			}
			for _, path := range []string{u.records, u.keptPath("v1.0.0")} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("gate left %s: %v", path, err)
				}
			}
			if _, err := os.Stat(filepath.Join(u.gate.Store.Dir, "tool", "dl", u.latest, "tool_"+u.latest)); err != nil {
				t.Fatalf("gate did not retain the download: %v", err)
			}
		})
	}
}

func TestBinaryUnitRequiresRollbackBaseline(t *testing.T) {
	for _, tracked := range []bool{false, true} {
		t.Run(fmt.Sprintf("tracked=%t", tracked), func(t *testing.T) {
			u := newUnitFixture(t)
			statePath := u.gate.Store.Path("tool")
			var before string
			if tracked {
				if err := u.gate.Store.SaveBinary("tool", &state.BinaryState{
					InstalledTag: "v1.0.0", InstalledSHA256: testSum(u.assets["v1.0.0"]),
				}); err != nil {
					t.Fatal(err)
				}
				before = u.read(statePath)
			}
			if err := os.Remove(u.path); err != nil {
				t.Fatal(err)
			}
			bin := u.gate.Cfg.Binary("tool")
			bin.Hooks.Preflight, bin.Hooks.Gate = nil, nil
			u.flag("ready-forward", "9")
			_, err := u.gate.FollowBinary(t.Context(), "tool")
			const want = "tool: a unit binary needs an installed build to roll back to; install the first one by hand, then follow adopts it"
			if ExitCode(err) != 1 || err.Error() != want {
				t.Fatalf("follow without a rollback baseline = %v (exit %d), want %q", err, ExitCode(err), want)
			}
			if u.requests.Load() != 0 || u.read(u.calls) != "" {
				t.Fatal("missing baseline reached GitHub or the service")
			}
			absent := []string{u.path, u.records}
			if tracked {
				if u.read(statePath) != before {
					t.Fatal("missing baseline changed previously installed state")
				}
			} else {
				absent = append(absent, statePath)
			}
			for _, path := range absent {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("no-baseline refusal left %s: %v", path, err)
				}
			}
		})
	}
}

func TestBinaryUnitRecoverGateRefusal(t *testing.T) {
	for _, tc := range []struct {
		rc   string
		code int
	}{{"3", 0}, {"1", 1}} {
		t.Run(tc.rc, func(t *testing.T) {
			u := newUnitFixture(t)
			u.flag("gate-late", tc.rc)
			crashBinaryAt(t, u.releaseFixture, checkpointGateBackupRemoved)
			u.follow(3, "", "")
			calls := u.read(u.calls)
			result, err := u.gate.RecoverBinary(t.Context(), "tool")
			if ExitCode(err) != tc.code || (tc.code == 0 && (result == nil || result.Action != FollowWaiting || result.Reason != "gate")) {
				t.Fatalf("recover after gate rc %s = %+v, %v (exit %d)", tc.rc, result, err, ExitCode(err))
			}
			u.assertInstalled("v1.0.0")
			if state := u.state(); state.Hold != nil || state.LastOp != nil || len(state.Kept) != 0 {
				t.Fatalf("gate recovery changed state: %+v", state)
			}
			if u.read(u.calls) != calls {
				t.Fatal("gate cleanup replay ran unit hooks")
			}
			for _, path := range []string{u.keptPath("v1.0.0"), u.records} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("gate cleanup left %s: %v", path, err)
				}
			}
			if matches, err := filepath.Glob(filepath.Join(u.dir, config.BinaryWorkPrefix(u.path)+"*")); err != nil || len(matches) != 0 {
				t.Fatalf("gate cleanup left staged work: %v, %v", matches, err)
			}
		})
	}
}

func TestBinaryUnitRecoverUnconfirmedRollbackRestart(t *testing.T) {
	t.Parallel()
	u := newUnitFixture(t)
	u.flag("ready-forward", "9")
	u.enableHealth()
	crashBinaryAt(t, u.releaseFixture, checkpointRollbackRestarted)
	p := u.state().Pending
	if p == nil || p.RollbackStep != "restart" {
		t.Fatalf("pending = %+v, want unconfirmed restart", p)
	}
	u.follow(3, "", "")
	if _, err := u.gate.RecoverBinary(t.Context(), "tool"); ExitCode(err) != 1 {
		t.Fatalf("recover: %v", err)
	}
	u.assertInstalled("v1.0.0")
	id := u.assertUnitRecord("failure", "9", "ready")
	if id != p.OpID {
		t.Fatalf("record op ID %s, want %s", id, p.OpID)
	}
	u.assertHooks(id, "preflight/forward", "gate/forward", "gate/forward", "restart/forward",
		"ready/forward", "restart/rollback", "restart/rollback", "ready/rollback")
	if calls := u.read(u.calls); strings.Count(calls, "checked|rollback|403\n") < 2 {
		t.Fatalf("rollback window did not pass on the restarted unit: %s", calls)
	}
}

func TestBinaryUnitRecoverUnconfirmedRestartFailure(t *testing.T) {
	u := newUnitFixture(t)
	u.flag("ready-forward", "9")
	crashBinaryAt(t, u.releaseFixture, checkpointRollbackRestarted)
	p := u.state().Pending
	if p == nil || p.RollbackStep != "restart" {
		t.Fatalf("pending = %+v, want unconfirmed restart", p)
	}
	// A changed service invocation is compatible with a wrapper that
	// stopped before its remaining work finished.
	u.flag("restart-rollback", "8")
	if _, err := u.gate.RecoverBinary(t.Context(), "tool"); ExitCode(err) != 3 {
		t.Fatalf("recover with failed restart wrapper = %v (exit %d), want 3", err, ExitCode(err))
	}
	if pending := u.state().Pending; pending == nil || pending.RollbackStep != "restart" || pending.OpID != p.OpID {
		t.Fatalf("pending after failed restart = %+v", pending)
	}
	id := u.assertUnitRecord("failure", "rollback_restart", "restart")
	u.assertHooks(id, "preflight/forward", "gate/forward", "gate/forward", "restart/forward",
		"ready/forward", "restart/rollback", "restart/rollback")
}

func TestBinaryUnitRollbackWithoutInvocationID(t *testing.T) {
	u := newUnitFixture(t)
	u.flag("no-invocation-id", "")
	u.flag("ready-forward", "9")
	u.follow(1, "", "")
	u.assertInstalled("v1.0.0")
	id := u.assertUnitRecord("failure", "9", "ready")
	u.assertHooks(id, "preflight/forward", "gate/forward", "gate/forward", "restart/forward",
		"ready/forward", "restart/rollback", "ready/rollback")
}

func TestBinaryUnitHealthRollback(t *testing.T) {
	for _, tc := range []struct{ flag, failed, reason string }{
		{"ready-forward", "ready", "health_failed"},
		{"change-pid", "health", "health_failed"},
		{"restart-forward", "restart", "start_failed"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			t.Parallel()
			u := newUnitFixture(t)
			u.flag(tc.flag, "9")
			u.flag("scope", "system")
			u.gate.Cfg.Binary("tool").Unit.Scope = "system"
			u.enableHealth()
			u.follow(1, "", "")
			u.assertInstalled("v1.0.0")
			s := u.state()
			if s.Hold == nil || s.Hold.Reason != tc.reason {
				t.Fatalf("hold = %+v", s.Hold)
			}
			want := []string{"preflight/forward", "gate/forward", "gate/forward", "restart/forward"}
			step := "8"
			if tc.failed != "restart" {
				step = "9"
				want = append(want, "ready/forward")
			}
			if tc.failed == "health" {
				want = append(want, "after_ready/forward")
			}
			id := u.assertUnitRecord("failure", step, tc.failed)
			u.assertHooks(id, append(want, "restart/rollback", "ready/rollback")...)
			if strings.Count(u.read(u.calls), "checked|rollback|") < 2 {
				t.Fatalf("missing rollback window: %s", u.read(u.calls))
			}
		})
	}
}

func TestBinaryUnitRollbackFailure(t *testing.T) {
	for _, tc := range []struct{ flag, step string }{
		{"ready-rollback", "health"},
		{"restart-rollback", "restart"},
	} {
		t.Run(tc.step, func(t *testing.T) {
			u := newUnitFixture(t)
			u.flag("ready-forward", "9")
			u.flag(tc.flag, "8")
			u.follow(3, "", "")
			s := u.state()
			if s.Hold == nil || s.Hold.Reason != "health_failed" || s.Pending == nil ||
				s.Pending.Phase != state.BinaryRollingBack || s.Pending.RollbackStep != tc.step ||
				u.read(u.path) != u.assets["v1.0.0"] {
				t.Fatalf("wrong rollback state: %+v", s)
			}
			id := u.assertUnitRecord("failure", "rollback_"+tc.step, tc.step)
			before := u.recordLines()[0]
			if err := os.Remove(filepath.Join(u.dir, tc.flag)); err != nil {
				t.Fatal(err)
			}
			if _, err := u.gate.RecoverBinary(t.Context(), "tool"); ExitCode(err) != 1 {
				t.Fatalf("recover: %v", err)
			}
			u.assertInstalled("v1.0.0")
			if lines := u.recordLines(); len(lines) != 1 || lines[0] != before || id != s.Pending.OpID {
				t.Fatalf("recover changed the first failure record: %q, intent %+v", lines, s.Pending)
			}
		})
	}
}

func TestBinaryUnitRecover(t *testing.T) {
	for _, tc := range []struct {
		point                              binaryCheckpoint
		phase                              state.BinaryPhase
		step, recordStep, recordName, hold string
		forwardRestart                     bool
	}{
		{checkpointStarting, state.BinaryStarting, "", "8", "switch", "interrupted", false},
		{checkpointSwitched, state.BinaryStarting, "", "8", "switch", "start_failed", false},
		{checkpointVerifying, state.BinaryVerifying, "", "9", "health", "health_failed", true},
		{checkpointRollbackRestore, state.BinaryRollingBack, "restore", "9", "ready", "health_failed", true},
		{checkpointRollbackRestart, state.BinaryRollingBack, "restart", "9", "ready", "health_failed", true},
		{checkpointRollbackHealth, state.BinaryRollingBack, "health", "9", "ready", "health_failed", true},
		{checkpointRollbackFinalizing, state.BinaryRollbackFinalizing, "health", "9", "ready", "health_failed", true},
	} {
		t.Run(string(tc.point), func(t *testing.T) {
			u := newUnitFixture(t)
			u.flag("ready-forward", "9")
			crashBinaryAt(t, u.releaseFixture, tc.point)
			p := u.state().Pending
			if p == nil || p.Phase != tc.phase || p.RollbackStep != tc.step {
				t.Fatalf("pending = %+v", p)
			}
			u.follow(3, "", "")
			if _, err := u.gate.RecoverBinary(t.Context(), "tool"); ExitCode(err) != 1 {
				t.Fatalf("recover: %v", err)
			}
			u.assertInstalled("v1.0.0")
			if hold := u.state().Hold; hold == nil || hold.Reason != tc.hold {
				t.Fatalf("hold = %+v", hold)
			}
			id := u.assertUnitRecord("failure", tc.recordStep, tc.recordName)
			if id != p.OpID {
				t.Fatalf("record op ID %s, want %s", id, p.OpID)
			}
			if tc.phase == state.BinaryRollbackFinalizing && u.recordLines()[0] != string(p.Record) {
				t.Fatal("rollback finalization did not replay byte-identical payload")
			}
			want := []string{"preflight/forward", "gate/forward"}
			if tc.point != checkpointStarting {
				want = append(want, "gate/forward")
			}
			if tc.forwardRestart {
				want = append(want, "restart/forward")
			}
			if tc.recordName == "ready" {
				want = append(want, "ready/forward")
			}
			if tc.hold != "interrupted" {
				want = append(want, "restart/rollback")
			}
			u.assertHooks(id, append(want, "ready/rollback")...)
			calls, statePath := u.read(u.calls), u.gate.Store.Path("tool")
			committed := u.read(statePath)
			if res, err := u.gate.RecoverBinary(t.Context(), "tool"); err != nil || res.Action != "idle" {
				t.Fatalf("second recover = %+v, %v", res, err)
			}
			if u.read(statePath) != committed || u.read(u.calls) != calls || len(u.recordLines()) != 1 {
				t.Fatal("second recover changed state or ran hooks")
			}
		})
	}
}

func TestBinaryUnitWindowTimeoutAllowsRollback(t *testing.T) {
	t.Parallel()
	u := newUnitFixture(t)
	u.enableHealth()
	u.flag("slow-health", "")
	timeout := config.Duration(15 * time.Second)
	u.gate.Cfg.Binary("tool").Timeout = &timeout
	u.follow(1, "", "")
	u.assertInstalled("v1.0.0")
	if hold := u.state().Hold; hold == nil || hold.Reason != "health_failed" {
		t.Fatalf("hold = %+v", hold)
	}
	id := u.assertUnitRecord("failure", "9", "health")
	u.assertHooks(id, "preflight/forward", "gate/forward", "gate/forward", "restart/forward", "ready/forward",
		"after_ready/forward", "restart/rollback", "ready/rollback")
	if log := u.log.String(); !strings.Contains(log, "hook health: rc -1") || !strings.Contains(log, "hook health: rc 0") {
		t.Fatalf("missing forward deadline or passing rollback health in hook log: %q", log)
	}
	if strings.Count(u.read(u.calls), "checked|rollback|") < 2 {
		t.Fatalf("missing rollback window: %s", u.read(u.calls))
	}
}
