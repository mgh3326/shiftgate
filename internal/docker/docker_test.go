package docker

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseInspectReportsUptimeFields(t *testing.T) {
	c, ok, err := parseInspect("x", `{"Id":"abc","RestartCount":2,"State":{"Running":true,"Status":"running","StartedAt":"2026-11-01T07:00:00.123456789Z"},"Config":{"Labels":{"a":"b"}}}`)
	if err != nil || !ok || c.RestartCount != 2 || c.Status != "running" || !c.Running ||
		!c.StartedAt.Equal(time.Date(2026, 11, 1, 7, 0, 0, 123456789, time.UTC)) {
		t.Fatalf("%+v %v %v", c, ok, err)
	}
	c, _, _ = parseInspect("x", `{"State":{"Status":"created","StartedAt":"0001-01-01T00:00:00Z"}}`)
	if !c.StartedAt.IsZero() {
		t.Fatalf("never-started container: %+v", c)
	}
}

func TestArgListOneShotAndLogOpts(t *testing.T) {
	s := RunSpec{Name: "n", Image: "img@sha256:1", OneShot: true, LogOpts: []string{"max-size=10m"}, RunArgs: []string{"-v", "/a:/a"}, Args: []string{"migrate"}}
	want := []string{"run", "--rm", "--name", "n", "--log-driver", "json-file", "--log-opt", "max-size=10m", "-v", "/a:/a", "img@sha256:1", "migrate"}
	if got := s.ArgList(); !slices.Equal(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
}

func TestComparePullReportsSharedLayersAndUnknownTransferBytes(t *testing.T) {
	previous := ImageInfo{Layers: []string{"base", "deps"}, Bytes: 900}
	report := ComparePull(ImageInfo{Layers: []string{"base", "deps", "app"}, Bytes: 1200}, &previous)
	if report.Layers == nil || *report.Layers != 3 || report.LayersAlreadyThere == nil || *report.LayersAlreadyThere != 2 ||
		report.LayersPulled == nil || *report.LayersPulled != 1 || report.BytesPulled != nil ||
		report.PreviousLayers == nil || *report.PreviousLayers != 2 || report.PreviousShared == nil || *report.PreviousShared != 2 {
		t.Fatalf("report: %+v", report)
	}
}

func fingerprintSpec() RunSpec {
	return RunSpec{
		Name:     "shiftgate-web-blue",
		Image:    "registry.example.test/team/web@sha256:" + strings.Repeat("a", 64),
		Labels:   map[string]string{LabelService: "web", LabelColor: "blue", LabelDigest: "sha256:" + strings.Repeat("a", 64)},
		EnvFiles: []string{"/etc/web/app.env"},
		Env:      map[string]string{"A": "1", "B": "2", "C": "3"},
		Publish:  "127.0.0.1:18080:8080",
		RunArgs:  []string{"--read-only"},
		Args:     []string{"serve", "--port", "8080"},
		LogOpts:  []string{"max-size=10m", "max-file=3"},
	}
}

func TestFingerprintIsStableAndSensitiveToRunSpec(t *testing.T) {
	base := fingerprintSpec()
	want := base.Fingerprint()
	if !strings.HasPrefix(want, "sha256:") || len(want) != len("sha256:")+64 {
		t.Fatalf("fingerprint %q is not sha256:<hex>", want)
	}

	// Map insertion order and nil versus empty lists do not change the value.
	same := fingerprintSpec()
	same.Env = map[string]string{}
	for _, k := range []string{"C", "B", "A"} {
		same.Env[k] = base.Env[k]
	}
	if got := same.Fingerprint(); got != want {
		t.Fatalf("same config, different map order: %s != %s", got, want)
	}
	empty := fingerprintSpec()
	empty.RunArgs = nil
	noArgs := fingerprintSpec()
	noArgs.RunArgs = []string{}
	if empty.Fingerprint() != noArgs.Fingerprint() {
		t.Fatal("nil and empty run_args must fingerprint alike")
	}

	// The spec label itself is not part of the value.
	labelled := fingerprintSpec()
	labelled.Labels[LabelSpec] = want
	if got := labelled.Fingerprint(); got != want {
		t.Fatalf("spec label changed the fingerprint: %s != %s", got, want)
	}

	changes := map[string]func(*RunSpec){
		"env value":      func(s *RunSpec) { s.Env["B"] = "changed" },
		"arg":            func(s *RunSpec) { s.Args[1] = "--port=9" },
		"run_arg":        func(s *RunSpec) { s.RunArgs = []string{"--rm"} },
		"env_files path": func(s *RunSpec) { s.EnvFiles = []string{"/etc/web/other.env"} },
		"log option":     func(s *RunSpec) { s.LogOpts[0] = "max-size=20m" },
	}
	for name, change := range changes {
		s := fingerprintSpec()
		change(&s)
		if got := s.Fingerprint(); got == want {
			t.Errorf("changing %s did not change the fingerprint", name)
		}
	}
}
