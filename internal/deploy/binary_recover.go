package deploy

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/mgh3326/shiftgate/internal/state"
)

func (g *Gate) RecoverBinary(ctx context.Context, name string) (*BinaryResult, error) {
	r, lock, err := g.beginBinary(name)
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()
	p := r.cur.Pending
	if p != nil && p.InstallPath != filepath.Clean(r.bin.Layout.File) {
		return nil, r.recoveryError("layout.file changed since op %s (recorded %q, configured %q)", p.OpID, p.InstallPath, r.bin.Layout.File)
	}
	pendingOp := ""
	if p != nil && !p.RecordHandled {
		pendingOp = p.OpID
	}
	r.retryRecords(ctx, name, pendingOp)
	if p == nil && len(r.cur.Kept) == 0 {
		return r.result("idle", r.cur.InstalledTag, ""), nil
	}
	host, err := r.Store.LockHost(true, r.hostWait())
	if err != nil {
		return nil, lockErr(err)
	}
	defer host.Unlock()
	if p == nil {
		// Also complete pruning if the process died after clearing the intent.
		r.prune(ctx)
		return r.result("idle", r.cur.InstalledTag, ""), nil
	}
	switch p.Phase {
	case state.BinaryStaging:
		return nil, r.abortBeforeSwitch(ctx, p, "interrupted", "7", "staging", errors.New("staging interrupted"))
	case state.BinaryStarting:
		sum, err := binaryDigest(p.InstallPath)
		if err != nil {
			return nil, r.recoveryError("identify installed file: %v", err)
		}
		if (p.Previous == nil && sum == "") || (p.Previous != nil && sum == p.Previous.SHA256) {
			return nil, r.abortBeforeSwitch(ctx, p, "interrupted", "8", "switch", errors.New("switch interrupted"))
		}
		if sum != p.Candidate.SHA256 {
			return nil, r.recoveryError("installed file matches neither side of the switch")
		}
		return nil, r.restore(ctx, p, errors.New("interrupted after switch"))
	case state.BinaryRollingBack:
		return nil, r.restore(ctx, p, errors.New("interrupted while restoring the previous binary"))
	case state.BinaryRollbackFinalizing:
		if err := r.finish(ctx, p); err != nil {
			return nil, err
		}
		return nil, fail(CodeFailed, "%s: recovered failed %s of %s", name, p.Op, p.Tag)
	case state.BinaryFinalizing:
		if err := r.finish(ctx, p); err != nil {
			return nil, err
		}
		r.prune(ctx)
		return r.result(FollowDeployed, p.Tag, ""), nil
	default:
		return nil, r.recoveryError("unknown phase %q", p.Phase)
	}
}

func (r *binaryRun) abortBeforeSwitch(ctx context.Context, p *state.BinaryIntent, reason, step, name string, cause error) error {
	if p.CreatedTarget {
		if err := removeSyncedFile(p.InstallPath + ".new"); err != nil {
			return r.recoveryError("remove staged file after %s: %v", reason, err)
		}
	}
	return r.finishFailure(ctx, p, reason, step, name, cause)
}

func (r *binaryRun) finishFailure(ctx context.Context, p *state.BinaryIntent, reason, step, name string, cause error) error {
	r.cur.Hold = &state.BinaryHold{Tag: p.Tag, Reason: reason, At: r.now()}
	p.Phase = state.BinaryRollbackFinalizing
	if err := r.prepareRecord(p, "failure", reason, step, name); err != nil {
		return r.recoveryError("%s: save failure: %v", reason, err)
	}
	if err := r.finish(ctx, p); err != nil {
		return err
	}
	return fail(CodeFailed, "%s %s: %s: %v", r.bin.Name, p.Tag, reason, cause)
}

func (r *binaryRun) restore(ctx context.Context, p *state.BinaryIntent, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.bin.Timeout.D())
	defer cancel()
	if p.Phase != state.BinaryRollingBack {
		// The forward rename consumed its staged file. A restore must
		// establish separate ownership before touching a new .new file.
		p.CreatedTarget = false
	}
	p.Phase, p.RollbackStep = state.BinaryRollingBack, "restore"
	if err := r.saveIntent(p); err != nil {
		return err
	}
	if err := r.restorePrevious(ctx, p); err != nil {
		r.cur.Hold = &state.BinaryHold{Tag: p.Tag, Reason: "start_failed", At: r.now()}
		if saveErr := r.prepareRecord(p, "failure", "rollback_restore", "rollback_restore", "restore"); saveErr != nil {
			return r.recoveryError("restore failed (%v); save failure: %v", err, saveErr)
		}
		if !p.RecordHandled {
			if saveErr := r.deliverOrKeepRecord(ctx, r.bin.Name, p.OpID, p.Record); saveErr != nil {
				return r.recoveryError("restore failed (%v); persist failed record delivery: %v", err, saveErr)
			}
			p.RecordHandled = true
			if saveErr := r.saveIntent(p); saveErr != nil {
				return saveErr
			}
		}
		return r.recoveryError("rollback_restore: %v", err)
	}
	return r.finishFailure(ctx, p, "start_failed", "8", "switch", cause)
}

func (r *binaryRun) restorePrevious(ctx context.Context, p *state.BinaryIntent) error {
	files, err := openBinaryFiles(ctx, p.InstallPath)
	if err != nil {
		return err
	}
	sum, err := binaryDigest(files.path)
	if err != nil {
		return err
	}
	if p.Previous == nil {
		switch sum {
		case "":
			return nil
		case p.Candidate.SHA256:
			return removeSyncedFile(files.path)
		default:
			return errors.New("installed file changed before restore")
		}
	}
	if sum != p.Previous.SHA256 && sum != p.Candidate.SHA256 {
		return errors.New("installed file changed before restore")
	}
	if err := r.ensureStaged(ctx, files, p, *p.Previous); err != nil {
		return fmt.Errorf("stage previous binary: %w", err)
	}
	_, err = files.activate(ctx, p.Previous.SHA256)
	return err
}
