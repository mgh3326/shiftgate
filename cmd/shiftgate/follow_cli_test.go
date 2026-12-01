package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mgh3326/shiftgate/internal/deploy"
)

func TestCLIFollowInvalidConfig(t *testing.T) {
	const yaml = `
haproxy:
  allowed_binds: ["127.0.0.1"]
services:
  - name: web
    image: ghcr.io/example/web
    binds: ["127.0.0.1:8080"]
    ports: {blue: 18080, green: 18081}
    health: {http: /healthz}
    follow: `
	for _, block := range []string{
		`{require_status: []}`,
		`{require_status: ["deploy\nok"]}`,
		`{require_status: [deploy-ok], recheck: 30s}`,
	} {
		t.Run(block, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "services.yaml")
			if err := os.WriteFile(path, []byte(yaml+block+"\n"), 0o600); err != nil {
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
