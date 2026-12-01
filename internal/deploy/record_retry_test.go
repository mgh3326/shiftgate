package deploy

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mgh3326/shiftgate/internal/config"
)

func TestRetryContainerRecordSyncsSuccessfulRemoval(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queued.json")
	if err := os.WriteFile(path, []byte(`{"source":"queued"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	timeout := config.Duration(time.Second)
	removed := false
	g := &Gate{
		Cfg: &config.File{Record: &config.Record{Command: []string{"/bin/cat"}, Timeout: &timeout}},
		recordFileRemove: func(path string) error {
			removed = true
			return removeSyncedFile(path)
		},
	}
	if err := g.retryContainerRecord(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	if !removed {
		t.Fatal("accepted container record removal did not sync its directory")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("accepted record remains: %v", err)
	}
}
