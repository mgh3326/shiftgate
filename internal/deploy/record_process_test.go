package deploy

import (
	"testing"
	"time"
)

func TestTerminateMissingRecordProcessGroupReturnsImmediately(t *testing.T) {
	started := time.Now()
	if err := terminateRecordProcessGroup(1 << 30); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 250*time.Millisecond {
		t.Fatalf("missing process group took %s to terminate", elapsed)
	}
}
