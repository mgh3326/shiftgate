package main

import (
	"bytes"
	"context"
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
