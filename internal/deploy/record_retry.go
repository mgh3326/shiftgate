package deploy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/mgh3326/shiftgate/internal/config"
	"github.com/mgh3326/shiftgate/internal/state"
)

func (g *Gate) recordDir(service string) string {
	return filepath.Join(g.Store.Dir, service, "records")
}

// deliverOrKeepRecord sends a saved wire payload. A delivery error is
// recoverable once the same bytes are durable in the retry directory.
func (g *Gate) deliverOrKeepRecord(ctx context.Context, service, opID string, payload []byte, binary ...*binaryRun) error {
	var run *binaryRun
	if len(binary) != 0 {
		run = binary[0]
	}
	return g.deliverOrKeepRecordAfterError(ctx, service, opID, payload, nil, run)
}

func (g *Gate) deliverOrKeepRecordAfterError(ctx context.Context, service, opID string, payload []byte, deliveryErr error, run *binaryRun) error {
	if len(payload) == 0 || g.recordsDisabled(service) {
		return nil
	}
	dir := g.recordDir(service)
	if _, err := g.Cfg.Service(service); err == nil {
		lock, err := g.lockRecordQueue(context.Background(), service)
		if err != nil {
			return err
		}
		defer g.unlockRecordQueue(lock)
	}
	// Unit outcomes reach this path without lifecycle locks. Try the hook
	// first so an inaccessible retry directory cannot suppress delivery.
	bin := g.Cfg.Binary(service)
	unlockedUnit := run == nil && bin != nil && bin.Unit != nil
	if unlockedUnit && g.Cfg.Record != nil && deliveryErr == nil {
		deliveryErr = runRecordCommand(ctx, g.Cfg.Record, payload)
		if deliveryErr == nil {
			if path, err := recordPath(dir, opID, payload); err == nil {
				if err := removeSyncedFile(path); err != nil {
					g.logf("%s: clean up delivered record %s: %v", service, opID, err)
				}
			}
			return nil
		}
	}
	path, err := recordPath(dir, opID, payload)
	if err != nil {
		return err
	}
	if hook := g.Cfg.Record; hook != nil && deliveryErr == nil {
		if err := runRecordHook(ctx, hook, payload, run); err == nil {
			return removeSyncedFile(path)
		} else {
			deliveryErr = err
		}
	}
	if deliveryErr != nil && !unlockedUnit {
		g.logf("%s: record command failed (the operation result stands): %s", service, deliveryErr)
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

func (g *Gate) retryRecords(ctx context.Context, service, pendingOp string, run *binaryRun) {
	if g.Cfg.Record == nil || g.recordsDisabled(service) {
		return
	}
	if _, err := g.Cfg.Service(service); err == nil {
		g.retryContainerRecords(ctx, service)
		return
	}
	dir := g.recordDir(service)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		g.logf("%s: list pending records: %v", service, err)
		return
	}
	// A caller that holds no host lock takes it once for the whole batch,
	// and only when a record is actually delivered.
	var host *state.Lock
	if run != nil {
		host = run.host
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".json") || isPendingRecord(entry.Name(), pendingOp) {
			continue
		}
		if run != nil && host == nil {
			host, err = run.Store.LockHost(true, run.hostWait())
			if err != nil {
				g.logf("%s: lock host for record retry: %v", service, lockErr(err))
				return
			}
			defer host.Unlock()
		}
		path := filepath.Join(dir, entry.Name())
		if err := g.retryRecord(ctx, path, run, host); err != nil {
			g.logf("%s: retry record %s: %v", service, entry.Name(), err)
		}
	}
}

func (g *Gate) retryContainerRecords(ctx context.Context, service string) {
	passCtx, cancel := context.WithTimeout(ctx, g.Cfg.Record.Timeout.D())
	defer cancel()
	lock, err := g.lockRecordQueue(passCtx, service)
	if err != nil {
		if passCtx.Err() != nil {
			g.logf("%s: record retry budget ended before queue lock: %v", service, passCtx.Err())
		} else {
			g.logf("%s: lock record queue: %v", service, err)
		}
		return
	}
	defer g.unlockRecordQueue(lock)
	dir := g.recordDir(service)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		g.logf("%s: list pending records: %v", service, err)
		return
	}
	for _, entry := range entries {
		if passCtx.Err() != nil {
			return
		}
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		// Recovery owns an open intent's record. Read it right before this
		// record goes out: an operation can open one at any point in the pass.
		pendingOp, err := g.pendingServiceOp(service)
		if err != nil {
			g.logf("%s: inspect pending record intent: %v", service, err)
			return
		}
		if isPendingRecord(entry.Name(), pendingOp) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if err := g.retryContainerRecord(passCtx, path); err != nil {
			g.logf("%s: retry record %s: %v", service, entry.Name(), err)
			if passCtx.Err() != nil {
				return
			}
		}
	}
}

func recordPath(dir, opID string, payload []byte) (string, error) {
	legacyPath := filepath.Join(dir, opID+".json")
	legacy, err := os.ReadFile(legacyPath)
	if err == nil && bytes.Equal(legacy, payload) {
		return legacyPath, nil
	}
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}

	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	path := filepath.Join(dir, opID+"."+digest[:8]+".json")
	existing, err := os.ReadFile(path)
	if err == nil {
		if bytes.Equal(existing, payload) {
			return path, nil
		}
		path = filepath.Join(dir, opID+"."+digest+".json")
		existing, err = os.ReadFile(path)
	}
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if err == nil && !bytes.Equal(existing, payload) {
		return "", fmt.Errorf("record payload key collision for operation %s", opID)
	}
	return path, nil
}

func isPendingRecord(name, pendingOp string) bool {
	if pendingOp == "" {
		return false
	}
	stem := strings.TrimSuffix(name, ".json")
	opID, _, hasHash := strings.Cut(stem, ".")
	if !hasHash {
		opID = stem
	}
	return opID == pendingOp
}

func (g *Gate) lockRecordQueue(ctx context.Context, service string) (*os.File, error) {
	serviceDir := filepath.Join(g.Store.Dir, service)
	if err := os.MkdirAll(serviceDir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(serviceDir, "records.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			_ = f.Close()
			return nil, err
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = f.Close()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (g *Gate) unlockRecordQueue(lock *os.File) {
	if lock == nil {
		return
	}
	_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	_ = lock.Close()
}

func (g *Gate) retryServiceRecords(ctx context.Context, svc *config.Service) {
	if svc == nil || bool(svc.Record) {
		return
	}
	g.retryRecords(ctx, svc.Name, "", nil)
}

// pendingServiceOp returns the op ID of the service's open intent, read under
// the service lock; the lock is not held afterwards.
func (g *Gate) pendingServiceOp(service string) (string, error) {
	lock, err := g.Store.LockService(service)
	if err != nil {
		return "", fmt.Errorf("lock state: %w", err)
	}
	cur, loadErr := g.Store.Load(service)
	if err := lock.Unlock(); err != nil {
		return "", fmt.Errorf("unlock state: %w", err)
	}
	if errors.Is(loadErr, state.ErrNoState) {
		return "", nil
	}
	if loadErr != nil {
		return "", loadErr
	}
	if cur.Pending == nil {
		return "", nil
	}
	return cur.Pending.OpID, nil
}

func (g *Gate) recordsDisabled(name string) bool {
	if svc, err := g.Cfg.Service(name); err == nil && bool(svc.Record) {
		return true
	}
	if bin := g.Cfg.Binary(name); bin != nil && bool(bin.Record) {
		return true
	}
	return false
}

func (g *Gate) retryRecord(ctx context.Context, path string, run *binaryRun, host *state.Lock) error {
	payload, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if run == nil {
		err = runRecordCommand(ctx, g.Cfg.Record, payload)
	} else {
		err = runRecordCommand(ctx, g.Cfg.Record, payload, run.lock.File(), host.File())
	}
	if err != nil {
		return fmt.Errorf("record command failed: %w", err)
	}
	return os.Remove(path)
}

func (g *Gate) retryContainerRecord(ctx context.Context, path string) error {
	payload, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := runRecordCommand(ctx, g.Cfg.Record, payload); err != nil {
		return fmt.Errorf("record command failed: %w", err)
	}
	remove := g.recordFileRemove
	if remove == nil {
		remove = removeSyncedFile
	}
	return remove(path)
}
