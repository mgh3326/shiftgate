package deploy_test

import (
	"bytes"
	"context"
	"errors"

	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"

	"testing"
	"time"

	"github.com/mgh3326/shiftgate/internal/config"
	"github.com/mgh3326/shiftgate/internal/deploy"
	"github.com/mgh3326/shiftgate/internal/docker"
	"github.com/mgh3326/shiftgate/internal/state"
)

type beforeDeployPullCheck struct {
	docker.Engine
	t      *testing.T
	marker string
}

func (d beforeDeployPullCheck) Pull(ctx context.Context, ref string) error {
	d.t.Helper()
	if got := readBeforeDeployFile(d.t, d.marker); got != "ran\n" {
		d.t.Fatalf("hook marker at pull: %q, want exactly one invocation", got)
	}
	return d.Engine.Pull(ctx, ref)
}

func readBeforeDeployFile(t *testing.T, path string) string {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(got)
}

func setBeforeDeploy(h *harness, timeout time.Duration, command ...string) {
	if h.cfg.Services[0].Follow == nil {
		h.cfg.Services[0].Follow = &config.Follow{}
	}
	duration := config.Duration(timeout)
	h.cfg.Services[0].Follow.BeforeDeploy = &config.BeforeDeploy{Command: command, Timeout: &duration}
}

func TestFollowBeforeDeployRunsOnceBeforePull(t *testing.T) {
	h := newHarness(t)
	reg := withRegistry(t, h)
	reg.push("main", digest(1))
	marker := filepath.Join(t.TempDir(), "runs")
	setBeforeDeploy(h, time.Minute, "/bin/sh", "-c", `echo ran >> "$1"`, "hook", marker)
	h.gate.Docker = beforeDeployPullCheck{Engine: h.docker, t: t, marker: marker}
	if r, err := follow(t, h); err != nil || r.Action != deploy.FollowDeployed || h.state().Active.Digest != digest(1) {
		t.Fatalf("follow = %+v, %v", r, err)
	}
	if got := readBeforeDeployFile(t, marker); got != "ran\n" {
		t.Fatalf("hook marker after deploy: %q", got)
	}
}

func TestFollowBeforeDeployFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		gated bool
		rc    int
	}{
		{"exit", false, 1},
		{"exit with statuses", true, 1},
		{"start failure", false, 127},
		{"timeout with grandchild", false, 124},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			reg := withRegistry(t, h)
			reg.push("main", digest(2))
			h.mustDeploy(1)
			initial := h.state()
			initial.Hold = &state.Hold{Digest: digest(3), Reason: "rolled_back"}
			initial.Gate = &state.FollowGate{Digest: digest(3), Verdict: deploy.FollowWaiting, Reason: "pending", CheckedAt: time.Now()}
			if err := h.store.Save(initial); err != nil {
				t.Fatal(err)
			}
			statePath, swapPath := h.store.Path("web"), h.store.LogPath("web")
			stateBefore, swapsBefore := readBeforeDeployFile(t, statePath), readBeforeDeployFile(t, swapPath)
			pullsBefore, runsBefore := len(h.docker.callsWith("pull")), len(h.docker.callsWith("run "))
			var output bytes.Buffer
			h.gate.Log = &output

			wantPulls := 0
			if tc.gated {
				followWithStatuses(t, h, func(w http.ResponseWriter, _ *http.Request) {
					fmt.Fprint(w, passedStatuses)
				})
				h.docker.imageInfo[digest(2)] = docker.ImageInfo{Revision: revision1, Source: followSource}
				wantPulls = 1
			}
			dir := t.TempDir()
			pidFile, marker := filepath.Join(dir, "grandchild.pid"), filepath.Join(dir, "late")
			switch tc.rc {
			case 1:
				setBeforeDeploy(h, time.Minute, "/bin/sh", "-c", "echo hook-sentinel; echo hook-sentinel >&2; exit 1")
			case 127:
				setBeforeDeploy(h, time.Minute, filepath.Join(dir, "missing"))
			case 124:
				exe, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				setBeforeDeploy(h, time.Second, exe, "-test.run=^TestRecordHelper$", "--", "spawn-grandchild", dir, marker, pidFile)
			}

			wantErr := fmt.Sprintf("follow web: before_deploy failed (rc %d); not deploying %s this tick", tc.rc, digest(2)[:19])
			r, err := follow(t, h)
			if r != nil || deploy.ExitCode(err) != 1 || err.Error() != wantErr {
				t.Fatalf("follow = %+v, %v, want exit 1 with %q", r, err, wantErr)
			}
			if strings.Contains(output.String(), "hook-sentinel") {
				t.Fatalf("hook output leaked: %s", &output)
			}
			if got := len(h.docker.callsWith("pull")) - pullsBefore; got != wantPulls {
				t.Fatalf("candidate pulls = %d, want %d", got, wantPulls)
			}
			if len(h.docker.callsWith("run ")) != runsBefore ||
				readBeforeDeployFile(t, statePath) != stateBefore || readBeforeDeployFile(t, swapPath) != swapsBefore {
				t.Fatal("failed hook changed state or started a deploy")
			}
			if tc.rc == 124 {
				pid, err := strconv.Atoi(readBeforeDeployFile(t, pidFile))
				if err != nil {
					t.Fatal(err)
				}
				assertProcessGone(t, pid)
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatalf("grandchild wrote its marker: %v", err)
				}
			}

			setBeforeDeploy(h, time.Minute, "/bin/sh", "-c", "exit 0")
			if r, err := follow(t, h); err != nil || r.Action != deploy.FollowDeployed {
				t.Fatalf("retry = %+v, %v", r, err)
			}
		})
	}
}

func TestFollowBeforeDeploySkipsIneligibleDigestAndExplicitDeploy(t *testing.T) {
	h := newHarness(t)
	reg := withRegistry(t, h)
	followWithStatuses(t, h, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"statuses":[]}`)
	})
	setBeforeDeploy(h, time.Minute, "/bin/sh", "-c", "exit 1")
	h.mustDeploy(1)

	current := h.state()
	current.Hold = &state.Hold{Digest: digest(2), Reason: "rolled_back"}
	if err := h.store.Save(current); err != nil {
		t.Fatal(err)
	}
	h.docker.imageInfo[digest(3)] = docker.ImageInfo{Revision: revision1, Source: followSource}
	for _, tc := range []struct {
		candidate int
		action    string
	}{
		{1, deploy.FollowUpToDate},
		{2, deploy.FollowHeld},
		{3, deploy.FollowWaiting},
	} {
		reg.push("main", digest(tc.candidate))
		if r, err := follow(t, h); err != nil || r.Action != tc.action {
			t.Fatalf("follow = %+v, %v, want %s", r, err, tc.action)
		}
	}
}

func TestFollowBeforeDeployStatusErrorInvalidatesStaleGate(t *testing.T) {
	h := newHarness(t)
	reg := withRegistry(t, h)
	statusResponse := atomic.Value{}
	statusResponse.Store(`{"statuses":[]}`)
	requests := followWithStatuses(t, h, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, statusResponse.Load().(string))
	})
	setBeforeDeploy(h, time.Minute, "/bin/sh", "-c", "exit 0")
	h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: revision1, Source: followSource}
	reg.push("main", digest(1))
	checkWaiting(t, h, "status_pending:deploy-ok")
	initial := h.state()
	initial.Hold = &state.Hold{Digest: digest(3), Reason: "rolled_back"}
	if err := h.store.Save(initial); err != nil {
		t.Fatal(err)
	}

	reg.push("main", digest(2))
	h.docker.pullErr = errors.New("pull failed")
	if _, err := follow(t, h); deploy.ExitCode(err) != 1 {
		t.Fatalf("follow with failed pull: %v", err)
	}
	if got := h.state(); got.Gate != nil || got.Hold == nil || got.Hold.Digest != digest(3) {
		t.Fatalf("state after pull failure: gate=%+v, hold=%+v", got.Gate, got.Hold)
	}

	h.docker.pullErr = nil
	statusResponse.Store(passedStatuses)
	reg.push("main", digest(1))
	if r, err := follow(t, h); err != nil || r.Action != deploy.FollowDeployed || requests.Load() != 2 {
		t.Fatalf("follow after tag moved back = %+v, %v, requests = %d", r, err, requests.Load())
	}
}

// A waiting verdict whose save fails at the directory sync is already renamed
// into place. The failed run must not write the released hold back over it.
func TestFollowBeforeDeployWaitingSyncFailureDoesNotReviveHold(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	h := newHarness(t)
	reg := withRegistry(t, h)
	followWithStatuses(t, h, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"statuses":[]}`)
	})
	setBeforeDeploy(h, time.Minute, "/bin/sh", "-c", "exit 0")
	h.docker.imageInfo[digest(2)] = docker.ImageInfo{Revision: revision1, Source: followSource}
	if err := h.store.Save(&state.State{
		Service: "web",
		Hold:    &state.Hold{Digest: digest(3), Reason: "rolled_back"},
		Gate:    &state.FollowGate{Digest: digest(3), Verdict: deploy.FollowWaiting, Reason: "pending", CheckedAt: time.Now()},
	}); err != nil {
		t.Fatal(err)
	}
	reg.push("main", digest(2))

	// Write and search without read: the temp file and rename succeed, and
	// the directory sync (which opens the directory) fails.
	dir := filepath.Dir(h.store.Path("web"))
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	_, err := follow(t, h)
	if restore := os.Chmod(dir, 0o700); restore != nil {
		t.Fatal(restore)
	}
	if deploy.ExitCode(err) != 1 || err == nil || !strings.Contains(err.Error(), "write follow gate") {
		t.Fatalf("follow = %v, want the gate write failure", err)
	}
	got := h.state()
	if got.Hold != nil || got.Gate == nil || got.Gate.Digest != digest(2) || got.Gate.Reason != "status_pending:deploy-ok" {
		t.Fatalf("state after the failed sync: hold=%+v gate=%+v; want the new waiting verdict and no hold", got.Hold, got.Gate)
	}
}
