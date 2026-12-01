package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mgh3326/shiftgate/internal/deploy"
)

func TestInvalidRecordConfigExit(t *testing.T) {
	for _, tc := range []struct{ block, field string }{
		{"{command: [bin/true], target: oci}", "record.command"},
		{"{command: [], target: oci}", "record.command"},
		{"{command: [/bin/true], target: OCI}", "record.target"},
		{"{command: [/bin/true], target: oci, timeout: 0}", "record.timeout"},
	} {
		t.Run(tc.block, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "services.yaml")
			cfg := "haproxy: {allowed_binds: [127.0.0.1]}\nservices: []\nrecord: " + tc.block + "\n"
			if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			if got := run(context.Background(), []string{"--config", path, "status"}, io.Discard, &stderr); got != deploy.CodeConfig {
				t.Fatalf("exit code = %d, want %d", got, deploy.CodeConfig)
			}
			if !strings.Contains(stderr.String(), tc.field) {
				t.Fatalf("stderr = %q, want %s", stderr.String(), tc.field)
			}
		})
	}
}

func TestRecordOverrideOnlyOffExit(t *testing.T) {
	for _, tc := range []struct{ name, value string }{{"on", "on"}, {"false", "false"}, {"yes", "yes"}, {"null", "null"}, {"empty", ""}} {
		t.Run("service/"+tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "services.yaml")
			cfg := "haproxy: {allowed_binds: [127.0.0.1]}\nservices:\n  - name: web\n    image: ghcr.io/example/web\n    binds: [127.0.0.1:8080]\n    ports: {blue: 18080, green: 18081}\n    health: {http: /healthz}\n    record: " + tc.value + "\n"
			if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			if got := run(context.Background(), []string{"--config", path, "status"}, io.Discard, &stderr); got != deploy.CodeConfig {
				t.Fatalf("exit code = %d, want %d (%s)", got, deploy.CodeConfig, stderr.String())
			}
		})
		t.Run("binary/"+tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "services.yaml")
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			stateDir := filepath.Join(dir, "state")
			if err := os.Mkdir(stateDir, 0o700); err != nil {
				t.Fatal(err)
			}
			cfg := fmt.Sprintf("state_dir: %q\n", stateDir) + fmt.Sprintf("binaries:\n  - name: tool\n    record: %s\n    github: owner/repo\n    asset: tool\n    require_status: [deploy-ok]\n    version: ['{candidate}']\n    layout: {file: %q}\n", tc.value, filepath.Join(dir, "tool"))
			if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			if got := run(context.Background(), []string{"--config", path, "status"}, io.Discard, &stderr); got != deploy.CodeConfig {
				t.Fatalf("exit code = %d, want %d (%s)", got, deploy.CodeConfig, stderr.String())
			}
		})
	}
}
