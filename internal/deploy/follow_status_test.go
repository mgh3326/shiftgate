package deploy_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mgh3326/shiftgate/internal/config"
	"github.com/mgh3326/shiftgate/internal/deploy"
	"github.com/mgh3326/shiftgate/internal/docker"
	"github.com/mgh3326/shiftgate/internal/state"
)

const followSource = "https://github.com/example/web.git"

func followWithStatuses(t *testing.T, h *harness, serve http.HandlerFunc) *atomic.Int32 {
	t.Helper()
	recheck := config.Duration(5 * time.Minute)
	h.cfg.Services[0].Follow = &config.Follow{GitHub: "example/web", RequireStatus: []string{"deploy-ok", "lint"}, Recheck: &recheck}
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.Header.Get("Accept") != "application/vnd.github+json" || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected GitHub request: %s %s, Accept %q", r.Method, r.URL.Path, r.Header.Get("Accept"))
		}
		serve(w, r)
	}))
	t.Cleanup(srv.Close)
	h.gate.GitHubBaseURL = srv.URL
	return &requests
}

const passedStatuses = `{"statuses":[
	{"context":"deploy-ok","state":"failure","created_at":"2026-11-01T00:00:00Z"},
	{"context":"deploy-ok","state":"success","created_at":"2026-11-01T00:01:00Z"},
	{"context":"lint","state":"success"}
]}`

func TestFollowStatusSuccessAndSkips(t *testing.T) {
	h := newHarness(t)
	reg := withRegistry(t, h)
	requests := followWithStatuses(t, h, func(w http.ResponseWriter, r *http.Request) {
		if want := "/repos/example/web/commits/" + revision1 + "/status"; r.URL.Path != want {
			t.Errorf("GitHub path = %s, want %s", r.URL.Path, want)
		}
		fmt.Fprint(w, passedStatuses)
	})
	h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: revision1, Source: followSource}
	reg.push("main", digest(1))

	if r, err := follow(t, h); err != nil || r.Action != deploy.FollowDeployed || h.state().Active.Digest != digest(1) {
		t.Fatalf("follow = %+v, %v", r, err)
	}
	if requests.Load() != 1 || len(h.docker.callsWith("pull")) != 1 {
		t.Fatalf("expected one status request and one pull, got %d and %v", requests.Load(), h.docker.callsWith("pull"))
	}
	if r, err := follow(t, h); err != nil || r.Action != deploy.FollowUpToDate {
		t.Fatalf("active follow = %+v, %v", r, err)
	}
	s := h.state()
	s.Hold = &state.Hold{Digest: digest(2), Reason: "rolled_back"}
	if err := h.store.Save(s); err != nil {
		t.Fatal(err)
	}
	reg.push("main", digest(2))
	if r, err := follow(t, h); err != nil || r.Action != deploy.FollowHeld {
		t.Fatalf("held follow = %+v, %v", r, err)
	}
	if requests.Load() != 1 || len(h.docker.callsWith("pull")) != 1 {
		t.Fatalf("active and held digests must skip pull and GitHub")
	}
	h.cfg.Services[0].Follow = nil
	reg.push("main", digest(3))
	if r, err := follow(t, h); err != nil || r.Action != deploy.FollowDeployed || requests.Load() != 1 {
		t.Fatalf("unconfigured follow = %+v, %v, requests=%d", r, err, requests.Load())
	}
}

func TestFollowStatusWaiting(t *testing.T) {
	for _, tc := range []struct {
		name, revision, source string
		code                   int
		body, reason           string
		calls                  int32
	}{
		{"pending", revision1, followSource, 200, `{"statuses":[{"context":"deploy-ok","state":"pending"}]}`, "status_pending:deploy-ok", 1},
		{"missing context", revision1, followSource, 200, `{"statuses":[]}`, "status_pending:deploy-ok", 1},
		{"failure", revision1, followSource, 200, `{"statuses":[{"context":"deploy-ok","state":"failure"}]}`, "status_failed:deploy-ok", 1},
		{"error", revision1, followSource, 200, `{"statuses":[{"context":"deploy-ok","state":"error"}]}`, "status_failed:deploy-ok", 1},
		{"HTTP 500", revision1, followSource, 500, "", "status_unreadable", 1},
		{"bad JSON", revision1, followSource, 200, `{"statuses":`, "status_unreadable", 1},
		{"missing revision", "", followSource, 0, "", "no_revision", 0},
		{"invalid revision", "not-a-sha", followSource, 0, "", "no_revision", 0},
		{"missing source", revision1, "", 0, "", "no_source", 0},
		{"source mismatch", revision1, "https://github.com/other/web", 0, "", "source_mismatch", 0},
		{"invalid source", revision1, "https://github.com/example/../web", 0, "", "no_source", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			reg := withRegistry(t, h)
			requests := followWithStatuses(t, h, func(w http.ResponseWriter, r *http.Request) {
				if tc.calls == 0 {
					t.Errorf("unexpected GitHub request: %s", r.URL.Path)
					return
				}
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.body)
			})
			h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: tc.revision, Source: tc.source}
			reg.push("main", digest(1))
			checkWaiting(t, h, tc.reason)
			if requests.Load() != tc.calls {
				t.Fatalf("requests=%d, want %d", requests.Load(), tc.calls)
			}
		})
	}
}

func checkWaiting(t *testing.T, h *harness, reason string) {
	t.Helper()
	r, err := follow(t, h)
	if err != nil || r.Action != deploy.FollowWaiting || r.Reason != reason || r.Deploy != nil {
		t.Fatalf("follow = %+v, %v; want waiting (%s)", r, err, reason)
	}
	s := h.state()
	if s.SchemaVersion != 1 || s.Active != nil || s.Pending != nil || s.Hold != nil || s.Gate == nil ||
		s.Gate.Digest != r.Digest || s.Gate.Reason != reason || s.Gate.Verdict != deploy.FollowWaiting || s.Gate.CheckedAt.IsZero() {
		t.Fatalf("unexpected state: %+v, gate=%+v", s, s.Gate)
	}
	if swap, err := h.store.LastSwap("web"); err != nil || swap != nil {
		t.Fatalf("waiting swap = %+v, %v", swap, err)
	}
}

func TestFollowStatusRechecksAndClearsGate(t *testing.T) {
	h := newHarness(t)
	reg := withRegistry(t, h)
	requests := followWithStatuses(t, h, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/example/web/commits/" + revision1 + "/status":
			fmt.Fprint(w, `{"statuses":[{"context":"deploy-ok","state":"pending"}]}`)
		case "/repos/example/web/commits/" + revision2 + "/status":
			fmt.Fprint(w, passedStatuses)
		default:
			t.Errorf("unexpected GitHub path %s", r.URL.Path)
		}
	})
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	h.gate.Now = func() time.Time { return now }
	h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: revision1, Source: followSource}
	h.docker.imageInfo[digest(2)] = docker.ImageInfo{Revision: revision2, Source: followSource}
	reg.push("main", digest(1))
	checkWaiting(t, h, "status_pending:deploy-ok")
	now = now.Add(time.Minute)
	checkWaiting(t, h, "status_pending:deploy-ok")
	if requests.Load() != 1 || !h.state().Gate.CheckedAt.Equal(now.Add(-time.Minute)) {
		t.Fatalf("cached wait changed the request count or check time")
	}
	now = now.Add(4 * time.Minute)
	checkWaiting(t, h, "status_pending:deploy-ok")
	if requests.Load() != 2 || !h.state().Gate.CheckedAt.Equal(now) {
		t.Fatalf("expired wait did not make a new request and record its time")
	}
	reg.push("main", digest(2))
	if r, err := follow(t, h); err != nil || r.Action != deploy.FollowDeployed || requests.Load() != 3 {
		t.Fatalf("new digest follow = %+v, %v, requests=%d", r, err, requests.Load())
	}
	if s := h.state(); s.Gate != nil || s.Active.Digest != digest(2) {
		t.Fatalf("new digest state = %+v", s)
	}
}

func TestFollowStatusCaseInsensitive(t *testing.T) {
	h := newHarness(t)
	reg := withRegistry(t, h)
	requests := followWithStatuses(t, h, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"statuses":[{"context":"Deploy-OK","state":"success"},{"context":"lint","state":"success"}]}`)
	})
	h.cfg.Services[0].Follow.RequireStatus[1] = "LINT"
	h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: revision1, Source: followSource}
	reg.push("main", digest(1))
	if r, err := follow(t, h); err != nil || r.Action != deploy.FollowDeployed || requests.Load() != 1 {
		t.Fatalf("follow = %+v, %v, requests=%d", r, err, requests.Load())
	}
}

func TestFollowStatusRequestsMaximumPage(t *testing.T) {
	h := newHarness(t)
	reg := withRegistry(t, h)
	requests := followWithStatuses(t, h, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("per_page") != "100" {
			w.Header().Set("Link", `<https://api.github.com/repositories/1/commits/sha/status?page=2>; rel="next"`)
			fmt.Fprint(w, `{"statuses":[{"context":"deploy-ok","state":"success"}]}`)
			return
		}
		fmt.Fprint(w, passedStatuses)
	})
	h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: revision1, Source: followSource}
	reg.push("main", digest(1))
	if r, err := follow(t, h); err != nil || r.Action != deploy.FollowDeployed || requests.Load() != 1 {
		t.Fatalf("follow = %+v, %v, requests=%d", r, err, requests.Load())
	}
}

func TestFollowCachedWaitReleasesHold(t *testing.T) {
	h := newHarness(t)
	reg := withRegistry(t, h)
	requests := followWithStatuses(t, h, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"statuses":[]}`)
	})
	h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: revision1, Source: followSource}
	reg.push("main", digest(1))
	checkWaiting(t, h, "status_pending:deploy-ok")
	s := h.state()
	s.Hold = &state.Hold{Digest: digest(2), Reason: "rolled_back"}
	if err := h.store.Save(s); err != nil {
		t.Fatal(err)
	}
	checkWaiting(t, h, "status_pending:deploy-ok")
	if requests.Load() != 1 || !h.state().Gate.CheckedAt.Equal(s.Gate.CheckedAt) {
		t.Fatal("cached wait refreshed the status check")
	}
}

func TestFollowStatusUsesConfiguredRepository(t *testing.T) {
	h := newHarness(t)
	reg := withRegistry(t, h)
	requests := followWithStatuses(t, h, func(w http.ResponseWriter, r *http.Request) {
		if want := "/repos/example/web/commits/" + revision1 + "/status"; r.URL.Path != want {
			t.Errorf("GitHub path = %s, want %s", r.URL.Path, want)
		}
		fmt.Fprint(w, passedStatuses)
	})
	h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: revision1, Source: "https://github.com/Example/WEB.git"}
	reg.push("main", digest(1))
	if r, err := follow(t, h); err != nil || r.Action != deploy.FollowDeployed || requests.Load() != 1 {
		t.Fatalf("follow = %+v, %v, requests=%d", r, err, requests.Load())
	}
}

func TestFollowStatusImageErrorPreservesHold(t *testing.T) {
	h := newHarness(t)
	reg := withRegistry(t, h)
	requests := followWithStatuses(t, h, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected GitHub request: %s", r.URL.Path)
	})
	held := &state.Hold{Digest: digest(1), Reason: "rolled_back"}
	if err := h.store.Save(&state.State{Service: "web", Hold: held}); err != nil {
		t.Fatal(err)
	}
	reg.push("main", digest(2))
	for _, pullErr := range []error{fmt.Errorf("pull failed"), nil} {
		h.docker.pullErr = pullErr
		if r, err := follow(t, h); err == nil || r != nil {
			t.Fatalf("expected pull or inspect error, got %+v, %v", r, err)
		}
		if got := h.state().Hold; got == nil || got.Digest != held.Digest {
			t.Fatalf("hold = %+v, want digest %s", got, held.Digest)
		}
	}
	if requests.Load() != 0 {
		t.Fatalf("requests = %d, want 0", requests.Load())
	}
}

func TestFollowStatusDoesNotCombinePages(t *testing.T) {
	h := newHarness(t)
	reg := withRegistry(t, h)
	requests := followWithStatuses(t, h, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			fmt.Fprint(w, `{"statuses":[{"context":"lint","state":"success"}]}`)
			return
		}
		w.Header().Set("Link", `<https://api.github.com/repositories/1/commits/sha/status?page=2>; rel="next"`)
		fmt.Fprint(w, `{"statuses":[{"context":"deploy-ok","state":"success"}]}`)
	})
	h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: revision1, Source: followSource}
	reg.push("main", digest(1))
	checkWaiting(t, h, "status_pending:lint")
	if requests.Load() != 1 {
		t.Fatalf("requests = %d, want 1", requests.Load())
	}
}

func TestFollowStatusRejectsDockerDefaultPlatform(t *testing.T) {
	h := newHarness(t)
	reg := withRegistry(t, h)
	requests := followWithStatuses(t, h, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, passedStatuses)
	})
	h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: revision1, Source: followSource}
	reg.push("main", digest(1))
	t.Setenv("DOCKER_DEFAULT_PLATFORM", "linux/arm64")
	r, err := follow(t, h)
	const message = "follow.require_status needs DOCKER_DEFAULT_PLATFORM unset: inspection and docker run must select the same image"
	if deploy.ExitCode(err) != 78 || err.Error() != message || r != nil ||
		len(h.docker.callsWith("pull")) != 0 || requests.Load() != 0 {
		t.Fatalf("override: result=%+v err=%v pulls=%v requests=%d", r, err, h.docker.callsWith("pull"), requests.Load())
	}
	t.Setenv("DOCKER_DEFAULT_PLATFORM", "")
	if r, err := follow(t, h); err != nil || r.Action != deploy.FollowDeployed || requests.Load() != 1 {
		t.Fatalf("default platform: result=%+v err=%v requests=%d", r, err, requests.Load())
	}
}

func TestExplicitDeployPreservesOtherFollowGate(t *testing.T) {
	h := newHarness(t)
	reg := withRegistry(t, h)
	requests := followWithStatuses(t, h, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"statuses":[]}`)
	})
	h.docker.imageInfo[digest(1)] = docker.ImageInfo{Revision: revision1, Source: followSource}
	reg.push("main", digest(1))
	checkWaiting(t, h, "status_pending:deploy-ok")
	gate := *h.state().Gate
	if _, err := h.gate.Deploy(context.Background(), "web", digest(2)); err != nil {
		t.Fatal(err)
	}
	if got := h.state().Gate; got == nil || *got != gate {
		t.Fatalf("deploy of another digest: gate = %+v, want %+v", got, gate)
	}
	if result, err := follow(t, h); err != nil || result.Action != deploy.FollowWaiting || requests.Load() != 1 {
		t.Fatalf("cached follow: result=%+v err=%v requests=%d", result, err, requests.Load())
	}
	if _, err := h.gate.Deploy(context.Background(), "web", digest(1)); err != nil {
		t.Fatal(err)
	}
	if got := h.state().Gate; got != nil {
		t.Fatalf("deploy of waiting digest: gate = %+v, want nil", got)
	}
}
