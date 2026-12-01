package deploy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/mgh3326/shiftgate/internal/state"
)

func (g *Gate) recordDir(service string) string {
	return filepath.Join(g.Store.Dir, service, "records")
}

// deliverOrKeepRecord sends a saved wire payload. A delivery error is
// recoverable once the same bytes are durable in the retry directory.
func (r *binaryRun) deliverOrKeepRecord(ctx context.Context, service, opID string, payload []byte) error {
	if len(payload) == 0 {
		return nil
	}
	dir := r.recordDir(service)
	path := filepath.Join(dir, opID+".json")
	if hook := r.Cfg.Record; hook != nil {
		if err := runRecordCommand(context.WithoutCancel(ctx), hook, payload, r.lock.File()); err == nil {
			return removeSyncedFile(path)
		} else {
			r.logf("%s: record command failed (the operation result stands): %s", service, err)
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// Anchor records/ before clearing the intent that owns this payload.
	if err := syncBinaryDir(dir); err != nil {
		return err
	}
	return state.WriteFileAtomic(path, payload, 0o600)
}

func (r *binaryRun) retryRecords(ctx context.Context, service, pendingOp string) {
	if r.Cfg.Record == nil {
		return
	}
	dir := r.recordDir(service)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		r.logf("%s: list pending records: %v", service, err)
		return
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".json") || entry.Name() == pendingOp+".json" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if err := r.retryRecord(ctx, path); err != nil {
			r.logf("%s: retry record %s: %v", service, entry.Name(), err)
		}
	}
}

func (r *binaryRun) retryRecord(ctx context.Context, path string) error {
	payload, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := runRecordCommand(ctx, r.Cfg.Record, payload, r.lock.File()); err != nil {
		return fmt.Errorf("record command failed: %w", err)
	}
	return os.Remove(path)
}
