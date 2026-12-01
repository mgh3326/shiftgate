package deploy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/cryptotest"
	"time"

	"github.com/mgh3326/shiftgate/internal/config"
	"github.com/mgh3326/shiftgate/internal/deploy"
	"github.com/mgh3326/shiftgate/internal/docker"
	"github.com/mgh3326/shiftgate/internal/registry"
	"github.com/mgh3326/shiftgate/internal/state"
)

const revision1 = "1111111111111111111111111111111111111111"
const revision2 = "2222222222222222222222222222222222222222"

func TestRecordHelper(t *testing.T) {
	separator := -1
	for i, arg := range os.Args {
		if arg == "--" {
			separator = i
			break
		}
	}
	if separator < 0 || len(os.Args)-separator < 4 {
		return
	}
	args := os.Args[separator+1:]
	mode, dir, output := args[0], args[1], args[2]
	if mode == "grandchild" {
		time.Sleep(3 * time.Second)
		if err := os.WriteFile(output, []byte("late write"), 0600); err != nil {
			os.Exit(2)
		}
		os.Exit(0)
	}
	if mode == "slow-marker" {
		time.Sleep(6 * time.Second)
		if err := os.WriteFile(output, []byte("late write"), 0600); err != nil {
			os.Exit(2)
		}
		os.Exit(0)
	}
	if mode == "spawn-grandchild" {
		pidFile := args[3]
		child := exec.Command(os.Args[0], "-test.run=^TestRecordHelper$", "--", "grandchild", dir, output)
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pidFile, []byte(strconv.Itoa(child.Process.Pid)), 0600); err != nil {
			t.Fatal(err)
		}
		finished := make(chan error, 1)
		go func() { finished <- child.Wait() }()
		terminated := make(chan os.Signal, 1)
		signal.Notify(terminated, syscall.SIGTERM)
		defer signal.Stop(terminated)
		select {
		case <-terminated:
			<-finished
			os.Exit(0)
		case <-finished:
			os.Exit(0)
		}
	}
	if mode == "spawn-orphan" {
		pidFile := args[3]
		child := exec.Command(os.Args[0], "-test.run=^TestRecordHelper$", "--", "slow-marker", dir, output)
		child.Stdin = os.Stdin
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pidFile, []byte(strconv.Itoa(child.Process.Pid)), 0600); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	}
	if mode == "wait" {
		if len(args) > 3 {
			if err := os.WriteFile(args[3], []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(output, []byte("started"), 0600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour)
		os.Exit(0)
	}
	if mode == "timeout" {
		time.Sleep(time.Hour)
		os.Exit(2)
	}
	if mode == "exit" {
		fmt.Fprintln(os.Stdout, "hook stdout sentinel")
		fmt.Fprintln(os.Stderr, "hook stderr sentinel")
		os.Exit(1)
	}
	store := state.Store{Dir: dir}
	lock, err := store.LockService("web")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	current, err := store.Load("web")
	if err != nil || current.Pending != nil {
		t.Fatalf("state at hook invocation: %+v, %v", current, err)
	}
	if _, err := os.Stat(store.LogPath("web")); err != nil {
		t.Fatal(err)
	}
	payload, err := io.ReadAll(os.Stdin)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(output, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := fmt.Fprintln(file, string(payload)); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) configureRecord(mode string) string {
	h.t.Helper()
	exe, err := os.Executable()
	if err != nil {
		h.t.Fatal(err)
	}
	output := filepath.Join(h.t.TempDir(), "records")
	timeout := config.Duration(time.Second)
	if mode == "capture" || mode == "exit" {
		// The re-exec test binary has a one-second exit delay under -race.
		timeout = config.Duration(5 * time.Second)
	}
	h.cfg.Record = &config.Record{
		Command: []string{exe, "-test.run=^TestRecordHelper$", "--", mode, h.store.Dir, output},
		Target:  "oci", Timeout: &timeout,
	}
	return output
}

func TestRecordTimeoutKillsGrandchild(t *testing.T) {
	h := newHarness(t)
	h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: revision1}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	pidFile := filepath.Join(dir, "grandchild.pid")
	timeout := config.Duration(2 * time.Second)
	h.cfg.Record = &config.Record{
		Command: []string{exe, "-test.run=^TestRecordHelper$", "--", "spawn-grandchild", h.store.Dir, marker, pidFile},
		Target:  "oci", Timeout: &timeout,
	}
	if _, err := h.gate.Deploy(context.Background(), "web", digest(1)); err != nil {
		t.Fatal(err)
	}
	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("grandchild pid file: %v", err)
	}
	pid, err := strconv.Atoi(string(pidBytes))
	if err != nil {
		t.Fatalf("grandchild pid %q: %v", pidBytes, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("grandchild wrote marker after timeout: %v", err)
	}
	assertProcessGone(t, pid)
}

func TestRecordCancellationStopsHook(t *testing.T) {
	h := newHarness(t)
	h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: revision1}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "started")
	pidFile := filepath.Join(t.TempDir(), "hook.pid")
	timeout := config.Duration(5 * time.Second)
	h.cfg.Record = &config.Record{
		Command: []string{exe, "-test.run=^TestRecordHelper$", "--", "wait", h.store.Dir, marker, pidFile},
		Target:  "oci", Timeout: &timeout,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := h.gate.Deploy(ctx, "web", digest(1))
		done <- err
	}()
	waitForFile(t, marker)
	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("hook pid file: %v", err)
	}
	pid, err := strconv.Atoi(string(pidBytes))
	if err != nil {
		t.Fatalf("hook pid %q: %v", pidBytes, err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("deploy after cancellation: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("deploy did not return after hook cancellation")
	}
	assertProcessGone(t, pid)
}

func TestRecordWaitDelayKillsGrandchild(t *testing.T) {
	h := newHarness(t)
	h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: revision1}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	pidFile := filepath.Join(dir, "grandchild.pid")
	timeout := config.Duration(10 * time.Second)
	var hookLog bytes.Buffer
	h.gate.Log = &hookLog
	h.cfg.Record = &config.Record{
		Command: []string{exe, "-test.run=^TestRecordHelper$", "--", "spawn-orphan", h.store.Dir, marker, pidFile},
		Target:  strings.Repeat("x", 8<<20), Timeout: &timeout,
	}
	if _, err := h.gate.Deploy(context.Background(), "web", digest(1)); err != nil {
		t.Fatal(err)
	}
	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("grandchild pid file: %v", err)
	}
	pid, err := strconv.Atoi(string(pidBytes))
	if err != nil {
		t.Fatalf("grandchild pid %q: %v", pidBytes, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("grandchild wrote marker after stdin wait: %v", err)
	}
	if err := syscall.Kill(pid, 0); err == nil {
		t.Fatalf("grandchild pid %d remains; hook log: %s", pid, hookLog.String())
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}

func assertProcessGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("grandchild pid %d still exists (signal 0 error: %v)", pid, err)
	}
}

func readRecord(t *testing.T, output string) map[string]any {
	t.Helper()
	payload, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal(payload, &record); err != nil {
		t.Fatal(err)
	}
	return record
}

func TestDeployRecord(t *testing.T) {
	h := newHarness(t)
	h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: revision1}
	h.docker.imageInfo[digest(2)] = docker.ImageInfo{Revision: revision2}
	h.mustDeploy(1)
	output := h.configureRecord("capture")
	h.gate.Now = func() time.Time {
		return time.Date(2026, 12, 1, 19, 53, 21, 123456000, time.FixedZone("KST", 9*60*60))
	}
	result, err := h.gate.Deploy(context.Background(), "web", digest(2))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"approval_ref": nil, "deployed_at": "2026-12-01T10:53:21.123456Z",
		"deployed_ref": h.cfg.Services[0].Image + "@" + digest(2),
		"failed_step":  nil, "failed_step_name": nil, "head_sha": revision2,
		"included_prs": []any{}, "job_id": nil, "previous_ref": revision1,
		"release": nil, "result": "success", "schema": "deploy-record/v0",
		"service": "web", "source": "shiftgate deploy op " + result.OpID, "target": "oci",
	}
	if got := readRecord(t, output); !reflect.DeepEqual(got, want) {
		t.Fatalf("record = %#v, want %#v", got, want)
	}
}

func TestServiceRecordOptOutIsPerService(t *testing.T) {
	h := newHarness(t)
	output := h.configureRecord("capture")
	h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: revision1}
	h.cfg.Services[0].Record = true
	if _, err := h.gate.Deploy(context.Background(), "web", digest(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatalf("opted-out service called the record hook: %v", err)
	}
	if _, err := os.Stat(filepath.Join(h.store.Dir, "web", "records")); !os.IsNotExist(err) {
		t.Fatalf("opted-out service kept a record: %v", err)
	}

	other := *h.cfg.Services[0]
	other.Name = "api"
	other.Record = false
	h.cfg.Services = append(h.cfg.Services, &other)
	if _, err := h.gate.Deploy(context.Background(), "api", digest(1)); err != nil {
		t.Fatal(err)
	}
	lines, err := os.ReadFile(output)
	if err != nil || strings.Count(string(lines), "\n") != 1 || !strings.Contains(string(lines), `"service":"api"`) {
		t.Fatalf("default-enabled service record = %q, %v", lines, err)
	}
}

func TestContainerRecordFailureIsKeptAndRetriedBeforeNextDeploy(t *testing.T) {
	h := newHarness(t)
	h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: revision1}
	h.docker.imageInfo[digest(2)] = docker.ImageInfo{Revision: revision2}
	output := h.configureRecord("capture")
	captureCommand := append([]string(nil), h.cfg.Record.Command...)
	h.cfg.Record.Command = []string{"/bin/false"}
	first, err := h.gate.Deploy(context.Background(), "web", digest(1))
	if err != nil {
		t.Fatalf("hook failure changed deploy result: %v", err)
	}
	kept := filepath.Join(h.store.Dir, "web", "records", first.OpID+".json")
	payload, err := os.ReadFile(kept)
	if err != nil || !strings.Contains(string(payload), `"source":"shiftgate deploy op `+first.OpID+`"`) {
		t.Fatalf("kept record = %s, %v", payload, err)
	}

	h.cfg.Record.Command = captureCommand
	if _, err := h.gate.Deploy(context.Background(), "web", digest(2)); err != nil {
		t.Fatal(err)
	}
	lines, err := os.ReadFile(output)
	if err != nil || strings.Count(string(lines), "\n") != 2 || !strings.Contains(strings.Split(string(lines), "\n")[0], first.OpID) {
		t.Fatalf("retry and next record order = %q, %v", lines, err)
	}
	if _, err := os.Stat(kept); !os.IsNotExist(err) {
		t.Fatalf("accepted record was not deleted: %v", err)
	}
}

func TestUnhealthyDeployRecord(t *testing.T) {
	h := newHarness(t)
	h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: revision1}
	h.health.bad[digest(1)] = true
	_, baseline := h.gate.Deploy(context.Background(), "web", digest(1))

	h = newHarness(t)
	h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: revision1}
	h.health.bad[digest(1)] = true
	output := h.configureRecord("capture")
	_, err := h.gate.Deploy(context.Background(), "web", digest(1))
	if code := deploy.ExitCode(err); code != deploy.CodeFailed || code != deploy.ExitCode(baseline) {
		t.Fatalf("deploy error = %v, baseline = %v", err, baseline)
	}
	got := readRecord(t, output)
	if got["result"] != "failure" || got["failed_step"] != "unhealthy" || got["failed_step_name"] != h.state().LastError || got["previous_ref"] != nil {
		t.Fatalf("record = %#v", got)
	}
}

func TestRecordCommandFailureIsolation(t *testing.T) {
	run := func(t *testing.T, mode string) (int, []byte, []byte, string) {
		t.Helper()
		h := newHarness(t)
		h.gate.Now = func() time.Time { return time.Unix(0, 0) }
		h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: revision1}
		var log bytes.Buffer
		h.gate.Log = &log
		if mode != "" {
			h.configureRecord(mode)
		}
		if mode == "missing" {
			h.cfg.Record.Command = []string{filepath.Join(t.TempDir(), "missing")}
		}
		cryptotest.SetGlobalRandom(t, 7692)
		_, err := h.gate.Deploy(context.Background(), "web", digest(1))
		stateJSON, readErr := os.ReadFile(h.store.Path("web"))
		if readErr != nil {
			t.Fatal(readErr)
		}
		swapLog, readErr := os.ReadFile(h.store.LogPath("web"))
		if readErr != nil {
			t.Fatal(readErr)
		}
		return deploy.ExitCode(err), stateJSON, swapLog, log.String()
	}

	wantCode, wantState, wantLog, baseline := run(t, "")
	const prefix = "shiftgate: web: record command failed (the operation result stands): "
	if wantCode != 0 || strings.Contains(baseline, prefix) {
		t.Fatalf("baseline exit = %d, log = %q", wantCode, baseline)
	}
	for _, tc := range []struct{ mode, reason string }{
		{"exit", "exit status 1"}, {"timeout", "timed out after 1s"}, {"missing", "no such file or directory"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			code, stateJSON, swapLog, log := run(t, tc.mode)
			if code != wantCode || !bytes.Equal(stateJSON, wantState) || !bytes.Equal(swapLog, wantLog) {
				t.Fatalf("baseline differs: exit = %d, state = %s, swaps = %s", code, stateJSON, swapLog)
			}
			if strings.Count(log, prefix) != 1 || !strings.Contains(log, tc.reason) || strings.Contains(log, "sentinel") {
				t.Fatalf("unexpected log: %q", log)
			}
		})
	}
}

type recordResolver string

func (r recordResolver) Digest(context.Context, string, string, *registry.Credentials) (string, error) {
	return string(r), nil
}

func TestFollowRecord(t *testing.T) {
	h := newHarness(t)
	h.mustDeploy(1)
	current := h.state()
	current.Hold = &state.Hold{Digest: digest(2)}
	if err := h.store.Save(current); err != nil {
		t.Fatal(err)
	}
	output := h.configureRecord("capture")
	for i, action := range []string{deploy.FollowUpToDate, deploy.FollowHeld} {
		h.gate.Registry = recordResolver(digest(i + 1))
		result, err := h.gate.Follow(context.Background(), "web", "latest")
		if err != nil || result.Action != action {
			t.Fatalf("follow = %+v, %v, want %s", result, err, action)
		}
		if _, err := os.Stat(output); !os.IsNotExist(err) {
			t.Fatalf("follow %s invoked the command", action)
		}
	}

	h.gate.Registry = recordResolver(digest(3))
	var log bytes.Buffer
	h.gate.Log = &log
	result, err := h.gate.Follow(context.Background(), "web", "latest")
	if err != nil || result.Action != deploy.FollowDeployed {
		t.Fatalf("follow = %+v, %v", result, err)
	}
	record := readRecord(t, output)
	if record["source"] != "shiftgate follow op "+result.Deploy.OpID || record["head_sha"] != nil || record["previous_ref"] != nil {
		t.Fatalf("record = %#v", record)
	}
	if strings.Count(log.String(), "record command failed (the operation result stands): could not read an image revision label") != 1 {
		t.Fatalf("unexpected log: %q", log.String())
	}
}

func TestFollowUpToDateRetriesKeptContainerRecordOnce(t *testing.T) {
	h := newHarness(t)
	h.mustDeploy(1)
	output := h.configureRecord("capture")
	dir := filepath.Join(h.store.Dir, "web", "records")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(dir, "older-op.json")
	if err := os.WriteFile(kept, []byte(`{"schema":"deploy-record/v0","service":"web","source":"older-op"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	h.gate.Registry = recordResolver(digest(1))
	result, err := h.gate.Follow(context.Background(), "web", "latest")
	if err != nil || result.Action != deploy.FollowUpToDate {
		t.Fatalf("follow = %+v, %v", result, err)
	}
	lines, err := os.ReadFile(output)
	if err != nil || strings.Count(string(lines), "\n") != 1 || !strings.Contains(string(lines), "older-op") {
		t.Fatalf("follow retry output = %q, %v", lines, err)
	}
	if _, err := os.Stat(kept); !os.IsNotExist(err) {
		t.Fatalf("accepted kept record remains: %v", err)
	}

	if err := os.WriteFile(kept, []byte(`{"schema":"deploy-record/v0","service":"web","source":"older-op"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	h.cfg.Record.Command = []string{"/bin/false"}
	result, err = h.gate.Follow(context.Background(), "web", "latest")
	if err != nil || result.Action != deploy.FollowUpToDate {
		t.Fatalf("failing retry changed follow result: %+v, %v", result, err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("failing hook did not keep payload: %v", err)
	}
}

func TestRollbackAndRecoverRecords(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: revision1}
	h.docker.imageInfo[digest(2)] = docker.ImageInfo{Revision: revision2}
	h.mustDeploy(1)
	h.mustDeploy(2)
	output := h.configureRecord("capture")
	result, err := h.gate.Rollback(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	record := readRecord(t, output)
	if record["source"] != "shiftgate rollback op "+result.OpID || record["head_sha"] != revision1 || record["previous_ref"] != revision2 {
		t.Fatalf("rollback record = %#v", record)
	}

	current := h.state()
	current.Pending = &state.Intent{
		OpID: "interrupted", Op: "deploy", Phase: state.PhaseStarting,
		From: current.Active, To: *current.Previous, StartedAt: time.Now(),
	}
	if err := h.store.Save(current); err != nil {
		t.Fatal(err)
	}
	output = h.configureRecord("capture")
	if _, err := h.gate.Recover(ctx, "web"); err != nil {
		t.Fatal(err)
	}
	record = readRecord(t, output)
	if record["source"] != "shiftgate recover op interrupted" || record["failed_step"] != "recovered_abort" || record["head_sha"] != revision2 || record["previous_ref"] != revision1 {
		t.Fatalf("recover record = %#v", record)
	}
}
