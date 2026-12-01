package deploy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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
: <&4 && : <&5 || exit 78
name=$1
shift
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
	if len(lines) != 1 {
		f.t.Fatalf("want one failure record, got %q", lines)
	}
	var rec deployRecord
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil || rec.Result != "failure" ||
		rec.FailedStep == nil || *rec.FailedStep != step || rec.FailedStepName == nil || *rec.FailedStepName != name {
		f.t.Fatalf("wrong failure record: %s, %v", lines[0], err)
	}
}

func TestBinaryUnitAfterSwitch(t *testing.T) {
	for _, step := range []string{"restart", "ready", "health"} {
		t.Run(step, func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			b := f.unit()
			phase, stage := state.BinaryVerifying, "9"
			switch step {
			case "restart":
				b.Restart = []string{"/usr/bin/false"}
				phase, stage = state.BinaryStarting, "8"
			case "ready":
				b.Hooks.Ready = []string{"/usr/bin/false"}
			case "health":
				b.Hooks.Health = []string{"/bin/sh", "-c", `echo 43 > "$1"`, "health", filepath.Join(filepath.Dir(f.path), "pid")}
				b.HealthWindow = &config.BinaryHealthWindow{Duration: config.Duration(60 * time.Millisecond), Interval: config.Duration(20 * time.Millisecond)}
			}
			f.follow(3, "", "")
			p := f.state().Pending
			if p == nil || p.Phase != phase || p.FailedStep != step || !p.RecordHandled || f.read(f.path) != f.assets[f.latest] {
				t.Fatalf("unexpected post-switch state: %+v", p)
			}
			f.assertFailedUnitRecord(stage, step)
			f.assertUnitRecoveryReadOnly()
		})
	}
}

func (f *releaseFixture) assertUnitRecoveryReadOnly() {
	f.t.Helper()
	statePath := f.gate.Store.Path("tool")
	before := f.read(statePath)
	installed := f.read(f.path)
	if _, err := f.gate.RecoverBinary(f.t.Context(), "tool"); ExitCode(err) != 3 ||
		!strings.Contains(err.Error(), "automatic rollback arrives with hk 7814; restore by hand or wait") {
		f.t.Fatalf("recover = %v", err)
	}
	if f.read(statePath) != before || f.read(f.path) != installed {
		f.t.Fatal("recover changed installation or journal")
	}
}

func TestBinaryUnitRestartJournal(t *testing.T) {
	for _, point := range []binaryCheckpoint{checkpointRestartReturned, checkpointRestartSaved} {
		t.Run(string(point), func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			trace := f.ready + "-restarts"
			f.unit().Restart = []string{"/bin/sh", "-c", `echo "$2 $3" >> "$1"`, "restart", trace, "{op_id}", "{phase}"}
			f.interruptUnitAt(point)
			f.assertUnitRecoveryReadOnly()
			r, lock, err := f.gate.beginBinary("tool")
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Unlock()
			r.host, err = r.Store.LockHost(true, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer r.host.Unlock()
			p := r.cur.Pending
			want := p.OpID + " forward\n"
			if point == checkpointRestartReturned {
				want += want
			}
			// Exercise the replayable restart step directly. Public recover
			// leaves this intent for hk 7814.
			if err := r.restartUnit(t.Context(), p, "forward"); err != nil {
				t.Fatal(err)
			}
			if !f.state().Pending.RestartDone || f.read(trace) != want {
				t.Fatalf("restart journal or trace wrong: %+v, %q", f.state().Pending, f.read(trace))
			}
		})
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
	for _, point := range []binaryCheckpoint{checkpointStarting, checkpointSwitched} {
		t.Run(string(point), func(t *testing.T) {
			f := newReleaseFixture(t)
			f.old()
			f.unit()
			f.interruptUnitAt(point)
			if point == checkpointSwitched {
				f.assertUnitRecoveryReadOnly()
				return
			}
			if _, err := f.gate.RecoverBinary(t.Context(), "tool"); ExitCode(err) != 1 {
				t.Fatalf("recover before switch = %v", err)
			}
			f.assertInstalled("v1.0.0")
			f.assertFailedUnitRecord("8", "switch")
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
	f.assertUnitRecoveryReadOnly()
}
