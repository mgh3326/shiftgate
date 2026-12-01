package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/mgh3326/shiftgate/internal/deploy"
)

func TestInvalidRecordConfigExit(t *testing.T) {
	for _, block := range []string{
		"{command: [bin/true], target: oci}",
		"{command: [], target: oci}",
		"{command: [/bin/true], target: OCI}",
		"{command: [/bin/true], target: oci, timeout: 0}",
	} {
		t.Run(block, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "services.yaml")
			cfg := "services: []\nrecord: " + block + "\n"
			if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
				t.Fatal(err)
			}
			if got := run(context.Background(), []string{"--config", path, "status"}, io.Discard, io.Discard); got != deploy.CodeConfig {
				t.Fatalf("exit code = %d, want %d", got, deploy.CodeConfig)
			}
		})
	}
}
