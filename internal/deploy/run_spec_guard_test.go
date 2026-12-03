package deploy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/mgh3326/shiftgate/internal/config"
	"github.com/mgh3326/shiftgate/internal/deploy"
	"github.com/mgh3326/shiftgate/internal/docker"
	"github.com/mgh3326/shiftgate/internal/state"
)

func (h *harness) webService() *config.Service {
	h.t.Helper()
	svc, err := h.cfg.Service("web")
	if err != nil {
		h.t.Fatal(err)
	}
	return svc
}

// deployAfterEnvChange leaves blue (the previous colour) at digest 1 with the
// original env and green at the same digest under a changed env: the case of
// a repair that ran `deploy` at the digest already active.
func (h *harness) deployAfterEnvChange() {
	h.t.Helper()
	h.mustDeploy(1)
	h.webService().Env = map[string]string{"DATABASE_CA": "new-ca"}
	h.mustDeploy(1)
	if st := h.state(); st.Active.Color != config.Green || st.Previous.Color != config.Blue || !st.RollbackAvailable {
		h.t.Fatalf("setup: want green active over blue, got %+v", st)
	}
}

func previousSpecOf(t *testing.T, h *harness) string {
	t.Helper()
	for _, s := range h.gate.Status(context.Background()) {
		if s.Name == "web" {
			return s.PreviousSpec
		}
	}
	t.Fatal("status has no web service")
	return ""
}

func TestRollbackRefusesPreviousColourStartedFromOldConfig(t *testing.T) {
	h := newHarness(t)
	h.deployAfterEnvChange()
	before := h.state()
	swapsBefore := len(h.swaps())
	callsBefore := len(h.docker.calls)
	routerBefore := fmt.Sprint(h.fake.Get("bk_web", "blue"), h.fake.Get("bk_web", "green"))

	_, err := h.gate.Rollback(context.Background(), "web")
	if deploy.ExitCode(err) != deploy.CodeFailed {
		t.Fatalf("rollback with a changed run spec: exit %d, err %v", deploy.ExitCode(err), err)
	}
	for _, want := range []string{"--stale-spec", "shiftgate deploy web --digest " + digest(1)} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal must name %q: %v", want, err)
		}
	}
	after := h.state()
	if after.Pending != nil || after.Active.Color != before.Active.Color || after.Generation != before.Generation || !after.RollbackAvailable {
		t.Fatalf("refused rollback changed state: before %+v after %+v", before, after)
	}
	if n := len(h.swaps()); n != swapsBefore {
		t.Fatalf("refused rollback wrote a swap record: %d -> %d", swapsBefore, n)
	}
	if extra := h.docker.calls[callsBefore:]; len(extra) != 0 {
		t.Fatalf("refused rollback touched containers: %v", extra)
	}
	if routerAfter := fmt.Sprint(h.fake.Get("bk_web", "blue"), h.fake.Get("bk_web", "green")); routerAfter != routerBefore {
		t.Fatalf("refused rollback touched HAProxy: %s -> %s", routerBefore, routerAfter)
	}
	h.noReload()
}

func TestRollbackStaleSpecPromotesAndRecordsWarning(t *testing.T) {
	h := newHarness(t)
	h.deployAfterEnvChange()
	res, err := h.gate.RollbackStaleSpec(context.Background(), "web")
	if err != nil {
		t.Fatal(err)
	}
	if res.To.Color != config.Blue || res.To.Digest != digest(1) {
		t.Fatalf("rollback promoted %+v", res.To)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "--stale-spec") {
		t.Fatalf("result warnings: %v", res.Warnings)
	}
	lines := h.swaps()
	var rec state.SwapRecord
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Op != "rollback" || rec.Result != "ok" || len(rec.Warnings) != 1 || !strings.Contains(rec.Warnings[0], "--stale-spec") {
		t.Fatalf("swap record: %+v", rec)
	}
	if h.state().Active.Color != config.Blue {
		t.Fatalf("state after stale rollback: %+v", h.state().Active)
	}
	h.noReload()
}

func TestRollbackWithUnchangedConfigHasNoWarning(t *testing.T) {
	h := newHarness(t)
	h.mustDeploy(1)
	h.mustDeploy(2)
	var log bytes.Buffer
	h.gate.Log = &log
	res, err := h.gate.Rollback(context.Background(), "web")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 0 || strings.Contains(log.String(), "unknown") {
		t.Fatalf("unchanged config: warnings %v, log %q", res.Warnings, log.String())
	}
}

func TestRollbackWarnsButProceedsWhenPreviousHasNoSpecLabel(t *testing.T) {
	h := newHarness(t)
	h.mustDeploy(1)
	h.mustDeploy(2)
	delete(h.docker.containers["shiftgate-web-blue"].labels, docker.LabelSpec) // created by an older shiftgate
	var log bytes.Buffer
	h.gate.Log = &log
	res, err := h.gate.Rollback(context.Background(), "web")
	if err != nil {
		t.Fatal(err)
	}
	if res.To.Color != config.Blue {
		t.Fatalf("rollback promoted %+v", res.To)
	}
	if want := "run spec of shiftgate-web-blue unknown (created before shiftgate.spec)"; strings.Count(log.String(), want) != 1 {
		t.Fatalf("want one line %q, log %q", want, log.String())
	}
}

func TestRunSpecLabelFollowsTheRunSpec(t *testing.T) {
	h := newHarness(t)
	svc := h.webService()
	svc.Env = map[string]string{"MODE": "a", "TOKEN_FILE": "/run/web/token"}
	svc.Args = []string{"serve", "--port", "{port}"}
	svc.RunArgs = []string{"--read-only"}
	svc.EnvFiles = []string{"/etc/web/app.env"}
	label := func() string { return runSpecFor(h, config.Blue, digest(1)).Labels[docker.LabelSpec] }

	base := label()
	if !strings.HasPrefix(base, "sha256:") {
		t.Fatalf("label %q", base)
	}
	if again := label(); again != base {
		t.Fatalf("same config, two RunSpec calls: %s != %s", again, base)
	}
	if other := runSpecFor(h, config.Green, digest(1)).Labels[docker.LabelSpec]; other == base {
		t.Fatal("the colour is part of the spec: blue and green must differ")
	}
	changes := map[string]func(){
		"env value":      func() { svc.Env["MODE"] = "b" },
		"arg":            func() { svc.Args[0] = "worker" },
		"run_arg":        func() { svc.RunArgs = []string{"--rm"} },
		"env_files path": func() { svc.EnvFiles = []string{"/etc/web/other.env"} },
	}
	for name, change := range changes {
		svc.Env, svc.Args, svc.RunArgs, svc.EnvFiles = map[string]string{"MODE": "a", "TOKEN_FILE": "/run/web/token"},
			[]string{"serve", "--port", "{port}"}, []string{"--read-only"}, []string{"/etc/web/app.env"}
		change()
		if got := label(); got == base {
			t.Errorf("changing %s did not change the label", name)
		}
	}
}

func TestStatusReportsPreviousSpecAsCurrentStaleOrUnknown(t *testing.T) {
	first := newHarness(t)
	first.mustDeploy(1)
	if got := previousSpecOf(t, first); got != "" {
		t.Fatalf("no rollback target: previous_spec %q, want empty", got)
	}

	h := newHarness(t)
	h.deployAfterEnvChange()
	if got := previousSpecOf(t, h); got != "stale" {
		t.Fatalf("changed config: %q, want stale", got)
	}
	h.webService().Env = nil
	if got := previousSpecOf(t, h); got != "current" {
		t.Fatalf("config back as deployed: %q, want current", got)
	}
	delete(h.docker.containers["shiftgate-web-blue"].labels, docker.LabelSpec)
	if got := previousSpecOf(t, h); got != "unknown" {
		t.Fatalf("no spec label: %q, want unknown", got)
	}
	var web deploy.ServiceStatus
	for _, s := range h.gate.Status(context.Background()) {
		if s.Name == "web" {
			web = s
		}
	}
	b, err := json.Marshal(web)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"previous_spec":"unknown"`) {
		t.Fatalf("JSON status: %s", b)
	}
}
