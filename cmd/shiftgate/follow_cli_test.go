package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mgh3326/shiftgate/internal/deploy"
)

const followCLIConfig = `
haproxy:
  allowed_binds: ["127.0.0.1"]
services:
  - name: web
    image: ghcr.io/example/web
    binds: ["127.0.0.1:8080"]
    ports: {blue: 18080, green: 18081}
    health: {http: /healthz}
`

func TestCLIFollowInvalidConfig(t *testing.T) {
	for _, block := range []string{
		`    follow: {github: example/web, require_status: []}`,
		`    follow: {github: example/web, require_status: ["deploy\nok"]}`,
		`    follow: {github: example/web, require_status: [deploy-ok], recheck: 30s}`,
	} {
		t.Run(block, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "services.yaml")
			if err := os.WriteFile(path, []byte(followCLIConfig+block+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			code, out := (cli{t: t, config: path}).run("follow", "web", "--tag", "main")
			if code != 78 || !strings.Contains(out, "follow.") {
				t.Fatalf("want exit 78 and follow config error, got %d: %s", code, out)
			}
		})
	}
}

func TestCLIFollowWaitingOutput(t *testing.T) {
	var out bytes.Buffer
	printFollow(&out, &deploy.FollowResult{
		Service: "web", Tag: "main", Digest: "sha256:" + strings.Repeat("a", 64),
		Action: deploy.FollowWaiting, Reason: "status_pending:deploy-ok",
	})
	if want := "follow web: main is sha256:aaaaaaaaaaaa, waiting (status_pending:deploy-ok)\n"; out.String() != want {
		t.Fatalf("output = %q, want %q", out.String(), want)
	}
}

func TestCLIFollowRepositoryAndPlatformValidation(t *testing.T) {
	const follow = "    follow: {github: example/web, require_status: [deploy-ok]}\n"
	const platformError = "follow.require_status cannot be combined with --platform: the status check inspects the host's variant"
	for _, tc := range []struct{ name, service, message string }{
		{"missing repo", "    follow: {require_status: [deploy-ok]}", "follow.github"},
		{"invalid repo", "    follow: {github: https://github.com/example/web, require_status: [deploy-ok]}", "follow.github"},
		{"run_args separate", follow + "    run_args: [--platform, linux/arm64]", platformError},
		{"run_args equals", follow + "    run_args: [--platform=linux/arm64]", platformError},
		{"dot segment", "    follow: {github: example/.., require_status: [deploy-ok]}", "follow.github"},
		{"dot repository", "    follow: {github: example/., require_status: [deploy-ok]}", "follow.github"},
		{"invalid owner", "    follow: {github: -example/web, require_status: [deploy-ok]}", "follow.github"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "services.yaml")
			if err := os.WriteFile(path, []byte(followCLIConfig+tc.service+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			code, out := (cli{t: t, config: path}).run("follow", "web")
			if code != 78 || !strings.Contains(out, tc.message) {
				t.Fatalf("want exit 78 containing %q, got %d: %s", tc.message, code, out)
			}
		})
	}
}

func TestCLIFollowBeforeDeployInvalidConfig(t *testing.T) {
	for _, tc := range []struct{ hook, field string }{
		{"{command: [systemctl]}", "command"},
		{"{command: []}", "command"},
		{"{command: [/bin/true], timeout: 5s}", "timeout"},
		{"{command: [/bin/true], timeout: 31m}", "timeout"},
	} {
		t.Run(tc.hook, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "services.yaml")
			if err := os.WriteFile(path, []byte(followCLIConfig+"    follow: {before_deploy: "+tc.hook+"}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			code, out := (cli{t: t, config: path}).run("follow", "web", "--tag", "main")
			if code != 78 || !strings.Contains(out, "follow.before_deploy."+tc.field) {
				t.Fatalf("want exit 78 and %s validation, got %d: %s", tc.field, code, out)
			}
		})
	}
}

func TestCLIFollowHookRejectsIncompleteStatusGate(t *testing.T) {
	for _, status := range []string{
		"github: ''",
		"require_status: null",
		"recheck: 30s",
		"recheck: 5m",
		"recheck: null",
		"github: '', require_status: null",
		"<<: {github: '', require_status: null}",
	} {
		t.Run(status, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "services.yaml")
			cfg := followCLIConfig + "    follow: {before_deploy: {command: [/bin/sh]}, " + status + "}\n"
			if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
				t.Fatal(err)
			}
			// A bad tag forces a local exit if config validation lets the block through.
			code, out := (cli{t: t, config: path}).run("follow", "web", "--tag", "invalid/tag")
			if code != 78 || !strings.Contains(out, "follow.github") || !strings.Contains(out, "follow.require_status") {
				t.Fatalf("want exit 78 for incomplete status gate, got %d: %s", code, out)
			}
		})
	}
}
