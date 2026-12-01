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
	if deliveryErr != nil {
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

func (r *binaryRun) addPendingBinaryRecord(opID, step string, payload []byte) {
	if len(payload) == 0 {
		return
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(payload))
	r.addedRecords = append(r.addedRecords, state.BinaryPendingRecord{
		OpID: opID, Step: step, SHA256: digest, Payload: payload,
	})
}

// deliverPendingBinaryRecords runs only after the service command returns.
// Reload committed state rather than publishing any failed in-memory write.
func (g *Gate) deliverPendingBinaryRecords(ctx context.Context, name string) {
	if g.Cfg.Record == nil || g.recordsDisabled(name) {
		return
	}
	lock, err := g.Store.LockBinaryRecordDrain(name)
	if errors.Is(err, state.ErrLocked) {
		return // Another delivery pass owns the backlog.
	}
	if err != nil {
		g.logf("%s: lock pending binary records: %v", name, err)
		return
	}
	defer lock.Unlock()
	cur, err := g.Store.LoadBinary(name)
	if errors.Is(err, state.ErrNoState) {
		return
	}
	if err != nil {
		g.logf("%s: load pending binary records: %v", name, err)
		return
	}
	// This snapshot is for delivery and filtering only. The acknowledgement
	// below always reads the latest state before removing delivered entries.
	r := &binaryRun{Gate: g, bin: g.Cfg.Binary(name), cur: cur}
	ctx = context.WithoutCancel(ctx)
	pendingOp := ""
	if p := cur.Pending; p != nil && (!p.RecordHandled || (p.ForwardRecord != nil && !p.ForwardRecord.Handled)) {
		pendingOp = p.OpID
	}
	g.retryRecords(ctx, name, pendingOp, r)
	var delivered []state.BinaryPendingRecord
	for _, entry := range cur.PendingRecords {
		if err := r.deliverPendingBinaryRecord(ctx, entry); err != nil {
			g.logf("%s: retain pending record %s/%s: %v", name, entry.OpID, entry.Step, err)
		} else {
			delivered = append(delivered, entry)
		}
	}
	if len(delivered) != 0 {
		if err := g.Store.AcknowledgeBinaryRecords(name, delivered); err != nil {
			g.logf("%s: save delivered binary records: %v", name, err)
		}
	}
}

func (r *binaryRun) deliverPendingBinaryRecord(ctx context.Context, entry state.BinaryPendingRecord) error {
	if id, err := hex.DecodeString(entry.OpID); err != nil || len(id) != 8 {
		return fmt.Errorf("invalid pending record operation ID %q", entry.OpID)
	}
	if err := runRecordCommand(ctx, r.Cfg.Record, entry.Payload); err != nil {
		return r.deliverOrKeepRecordAfterError(ctx, r.bin.Name, entry.OpID, entry.Payload, err, r)
	}
	// A crash after publishing a queue file can leave the same bytes in
	// both places. The hook succeeded, so remove any matching queued copy.
	dir := r.recordDir(r.bin.Name)
	digest := fmt.Sprintf("%x", sha256.Sum256(entry.Payload))
	for _, stem := range []string{entry.OpID, entry.OpID + "." + digest[:8], entry.OpID + "." + digest} {
		path := filepath.Join(dir, stem+".json")
		if payload, err := os.ReadFile(path); err == nil && bytes.Equal(payload, entry.Payload) {
			if err := removeSyncedFile(path); err != nil {
				r.logf("%s: remove delivered binary record %s: %v", r.bin.Name, entry.OpID, err)
			}
		}
	}
	return nil
}

func (g *Gate) retryRecords(ctx context.Context, service, pendingOp string, run *binaryRun) {
	if g.Cfg.Record == nil || g.recordsDisabled(service) {
		return
	}
	if _, err := g.Cfg.Service(service); err == nil {
		g.retryContainerRecords(ctx, service, pendingOp)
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
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		var pending *state.BinaryIntent
		if isPendingRecord(entry.Name(), pendingOp) {
			pending = run.cur.Pending
			if pending == nil || run.bin.Unit == nil || pending.Phase != state.BinaryRollingBack {
				continue
			}
		}
		path := filepath.Join(dir, entry.Name())
		if err := g.retryRecord(ctx, path, run, pending); err != nil {
			g.logf("%s: retry record %s: %v", service, entry.Name(), err)
		}
	}
}

func (g *Gate) retryContainerRecords(ctx context.Context, service, pendingOp string) {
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
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".json") || isPendingRecord(entry.Name(), pendingOp) {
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
	lock, err := g.Store.LockService(svc.Name)
	if err != nil {
		g.logf("%s: lock state to inspect pending record intent: %v", svc.Name, err)
		return
	}
	cur, loadErr := g.Store.Load(svc.Name)
	unlockErr := lock.Unlock()
	if errors.Is(loadErr, state.ErrNoState) {
		loadErr = nil
	}
	if loadErr != nil {
		g.logf("%s: inspect pending record intent: %v", svc.Name, loadErr)
		return
	}
	if unlockErr != nil {
		g.logf("%s: unlock state after inspecting pending record intent: %v", svc.Name, unlockErr)
		return
	}
	pendingOp := ""
	if cur != nil && cur.Pending != nil {
		pendingOp = cur.Pending.OpID
	}
	g.retryRecords(ctx, svc.Name, pendingOp, nil)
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

func (g *Gate) retryRecord(ctx context.Context, path string, run *binaryRun, pending *state.BinaryIntent) error {
	payload, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if run != nil {
		for _, entry := range run.cur.PendingRecords {
			if isPendingRecord(filepath.Base(path), entry.OpID) && bytes.Equal(payload, entry.Payload) {
				return nil
			}
		}
	}
	if pending != nil {
		// The intent may own two payloads for the same op. Other records
		// for that op are independently eligible for delivery.
		if !pending.RecordHandled && bytes.Equal(payload, pending.Record) {
			return nil
		}
		if saved := pending.ForwardRecord; saved != nil && !saved.Handled && bytes.Equal(payload, saved.Payload) {
			return nil
		}
	}
	if err := runRecordHook(ctx, g.Cfg.Record, payload, run); err != nil {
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
