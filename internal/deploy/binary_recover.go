package deploy

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/mgh3326/shiftgate/internal/config"
	"github.com/mgh3326/shiftgate/internal/state"
)

func (g *Gate) RecoverBinary(ctx context.Context, name string) (*BinaryResult, error) {
	r, lock, err := g.beginBinary(name)
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()
	p := r.cur.Pending
	if p != nil {
		if p.InstallPath != r.path {
			return nil, r.recoveryError("layout.file changed since op %s (recorded %q, configured %q)", p.OpID, p.InstallPath, r.path)
		}
		if err := config.ValidateBinaryFile(r.path); err != nil {
			return nil, r.recoveryError("layout.file parent: %v", err)
		}
		if id, err := hex.DecodeString(p.OpID); err != nil || len(id) != 8 {
			return nil, r.recoveryError("invalid operation ID %q", p.OpID)
		}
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
	if err := r.openInstallDir(); err != nil {
		return nil, r.recoveryError("%v", err)
	}
	defer r.root.Close()
	if p == nil {
		// A failed attempt can leave a verified copy of the current
		// binary for a later attempt. Only a successful commit prunes.
		if r.cur.LastOp != nil && r.cur.LastOp.Result == "success" {
			r.prune(ctx)
		}
		return r.result("idle", r.cur.InstalledTag, ""), nil
	}
	for _, work := range []*state.BinaryWork{p.Staged, p.BackupWork} {
		if work == nil {
			continue
		}
		inode, regular, err := r.root.Inode(filepath.Base(work.Path))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, r.recoveryError("inspect journaled file %s: %v", work.Path, err)
		}
		if work.Inode == (state.BinaryInode{}) {
			r.logf("%s: work file has no journaled inode: %s", r.bin.Name, work.Path)
			continue
		}
		if !regular || inode != work.Inode {
			return nil, r.recoveryError("journaled file was replaced: %s", work.Path)
		}
	}
	switch p.Phase {
	case state.BinaryStaging:
		return nil, r.finishFailure(ctx, p, "interrupted", "7", "staging", errors.New("staging interrupted"))
	case state.BinaryGateRefused:
		return r.finishGateRefusal(p)
	case state.BinaryStarting:
		sum, err := (binaryFiles{path: p.InstallPath, dir: r.root}).digest(p.InstallPath)
		if err != nil {
			return nil, r.recoveryError("identify installed file: %v", err)
		}
		renamed := p.Staged != nil && r.ownedInstallFile(r.path, &p.Staged.Inode)
		if !p.SwitchComplete && !renamed &&
			((p.Previous == nil && sum == "") || (p.Previous != nil && sum == p.Previous.SHA256)) {
			return nil, r.startFailureBeforeSwitch(ctx, p, "interrupted", errors.New("switch interrupted"))
		}
		if sum != p.Candidate.SHA256 {
			return nil, r.recoveryError("installed file matches neither side of the switch")
		}
		return nil, r.restore(ctx, p, "start_failed", "8", "switch", errors.New("interrupted after switch"))
	case state.BinaryVerifying:
		if r.bin.Unit == nil {
			return nil, r.recoveryError("unit missing for verifying intent")
		}
		return nil, r.restore(ctx, p, "health_failed", "9", "health", errors.New("interrupted during verification"))
	case state.BinaryRollingBack:
		return nil, r.resumeRollback(ctx, p)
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

func (r *binaryRun) finishFailure(ctx context.Context, p *state.BinaryIntent, reason, step, name string, cause error) error {
	if !errors.Is(cause, errForeignBinaryFile) && !errors.Is(cause, errInstallDirChanged) {
		r.cur.Hold = &state.BinaryHold{Tag: p.Tag, Reason: reason, At: r.now()}
	}
	if r.root != nil {
		if err := r.syncInstallDir(); err != nil {
			return r.recoveryError("sync install directory before finishing failure: %v", err)
		}
	}
	if !errors.Is(cause, errInstallDirChanged) {
		r.rememberBackup(p)
	}
	p.Phase = state.BinaryRollbackFinalizing
	if err := r.prepareRecord(p, "failure", reason, step, name); err != nil {
		return r.recoveryError("%s: save failure: %v", reason, err)
	}
	r.checkpoint(checkpointRollbackFinalizing)
	if err := r.finish(ctx, p); err != nil {
		return err
	}
	return fail(CodeFailed, "%s %s: %s: %v", r.bin.Name, p.Tag, reason, cause)
}

func (r *binaryRun) startFailureBeforeSwitch(ctx context.Context, p *state.BinaryIntent, reason string, cause error) error {
	if r.bin.Unit == nil || errors.Is(cause, errInstallDirChanged) || errors.Is(cause, errForeignBinaryFile) {
		return r.finishFailure(ctx, p, reason, "8", "switch", cause)
	}
	p.Phase, p.RollbackStep = state.BinaryRollingBack, "health"
	p.Failure = &state.BinaryFailure{Reason: reason, Step: "8", Name: "switch", Detail: cause.Error()}
	if err := r.saveIntent(p); err != nil {
		return err
	}
	if err := r.restorePrevious(ctx, p); err != nil {
		r.cur.Hold = &state.BinaryHold{Tag: p.Tag, Reason: "start_failed", At: r.now()}
		if saveErr := r.prepareRecord(p, "failure", "rollback_restore", "rollback_restore", "restore"); saveErr != nil {
			return r.recoveryError("restore failed (%v); save failure: %v", err, saveErr)
		}
		if !p.RecordHandled {
			if saveErr := r.deliverOrKeepRecord(context.WithoutCancel(ctx), r.bin.Name, p.OpID, p.Record); saveErr != nil {
				return r.recoveryError("restore failed (%v); persist failed record delivery: %v", err, saveErr)
			}
			p.RecordHandled = true
			if saveErr := r.saveIntent(p); saveErr != nil {
				return saveErr
			}
		}
		return r.recoveryError("rollback_restore: %v", err)
	}
	// Retain the promoted inode before reserving a restore work file.
	p.StagedComplete = false
	if p.Staged != nil {
		p.RestoreFrom = &p.Staged.Inode
	}
	p.Phase, p.RollbackStep = state.BinaryRollingBack, "restore"
	p.Failure = &state.BinaryFailure{Reason: reason, Step: step, Name: name, Detail: cause.Error()}
	if err := r.saveIntent(p); err != nil {
		return err
	}
	return r.resumeRollback(ctx, p)
}

func (r *binaryRun) resumeRollback(ctx context.Context, p *state.BinaryIntent) error {
	// Rollback still has to run when the failed forward command used its
	// full budget. Each rollback attempt has its own bounded context.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.bin.Timeout.D())
	defer cancel()
	if p.Failure == nil {
		// An open journal written by slice a did not save the cause.
		p.Failure = &state.BinaryFailure{Reason: "start_failed", Step: "8", Name: "switch", Detail: "interrupted while restoring the previous binary"}
	}

	switch p.RollbackStep {
	case "restore":
		r.checkpoint(checkpointRollbackRestore)
		if r.bin.Unit != nil && p.Previous == nil {
			return r.rollbackFailure(ctx, p, errors.New("no previous binary to restart"))
		}
		if err := r.restorePrevious(ctx, p); err != nil {
			return r.rollbackFailure(ctx, p, err)
		}
		if r.bin.Unit == nil {
			break
		}
		p.RollbackStep = "restart"
		if err := r.saveIntent(p); err != nil {
			return err
		}
		fallthrough
	case "restart":
		if r.bin.Unit == nil {
			return r.recoveryError("unit missing for rollback restart")
		}
		r.checkpoint(checkpointRollbackRestart)
		if err := r.restartUnit(ctx, p, "rollback"); err != nil {
			return r.rollbackFailure(ctx, p, err)
		}
		r.checkpoint(checkpointRollbackRestarted)
		// The health step journals success of the entire command. If a
		// crash leaves restart pending, replay it with the same op_id.
		p.RollbackStep = "health"
		if err := r.saveIntent(p); err != nil {
			return err
		}
		fallthrough
	case "health":
		if r.bin.Unit == nil {
			return r.recoveryError("unit missing for rollback health")
		}
		r.checkpoint(checkpointRollbackHealth)
		if failure := r.checkUnit(ctx, p, "rollback"); failure != nil {
			return r.rollbackFailure(ctx, p, errors.New(failure.Detail))
		}
	default:
		return r.recoveryError("unknown rollback step %q", p.RollbackStep)
	}
	if p.Previous != nil {
		r.cur.Install(*p.Previous)
	}
	failure := p.Failure
	return r.finishFailure(ctx, p, failure.Reason, failure.Step, failure.Name, errors.New(failure.Detail))
}

func (r *binaryRun) rollbackFailure(ctx context.Context, p *state.BinaryIntent, cause error) error {
	step := "rollback_" + p.RollbackStep
	r.cur.Hold = &state.BinaryHold{Tag: p.Tag, Reason: p.Failure.Reason, At: r.now()}
	if err := r.prepareRecord(p, "failure", step, step, p.RollbackStep); err != nil {
		return r.recoveryError("%s failed (%v); save failure: %v", step, cause, err)
	}
	if !p.RecordHandled {
		if err := r.deliverOrKeepRecord(ctx, r.bin.Name, p.OpID, p.Record); err != nil {
			return r.recoveryError("%s failed (%v); persist failed record delivery: %v", step, cause, err)
		}
		p.RecordHandled = true
		if err := r.saveIntent(p); err != nil {
			return err
		}
	}
	return r.recoveryError("%s: %v", step, cause)
}

func (r *binaryRun) restorePrevious(ctx context.Context, p *state.BinaryIntent) error {
	files, err := openBinaryFiles(ctx, p.InstallPath, r.root)
	if err != nil {
		return err
	}
	sum, err := files.digest(files.path)
	if err != nil {
		return err
	}
	if p.Previous == nil {
		switch sum {
		case "":
			// A prior restore may have unlinked the file and stopped
			// before syncing the install directory.
			return r.syncInstallDir()
		case p.Candidate.SHA256:
			if p.RestoreFrom == nil || !r.ownedInstallFile(files.path, p.RestoreFrom) {
				return fmt.Errorf("%w: %s", errForeignBinaryFile, files.path)
			}
			if err := r.root.Remove(filepath.Base(files.path)); err != nil {
				return err
			}
			return r.syncInstallDir()
		default:
			return errors.New("installed file changed before restore")
		}
	}
	if sum != p.Previous.SHA256 {
		if sum != p.Candidate.SHA256 {
			return errors.New("installed file changed before restore")
		}
		// Check the forward installed inode before replacing it. During a
		// resumed restore, Staged may already identify the restore inode.
		if p.RestoreFrom == nil || !r.ownedInstallFile(files.path, p.RestoreFrom) {
			return fmt.Errorf("%w: %s", errForeignBinaryFile, files.path)
		}
	}
	if sum == p.Previous.SHA256 {
		if ok, err := files.matches(ctx, files.path, sum); err != nil {
			return err
		} else if ok {
			// The previous restore may have stopped after rename and
			// before syncing its directory.
			return r.syncInstallDir()
		}
	}
	if !r.ownedInstallFile(p.Previous.Path, p.Previous.Inode) {
		return fmt.Errorf("%w: %s", errForeignBinaryFile, p.Previous.Path)
	}
	if err := r.ensureStaged(ctx, files, p, *p.Previous); err != nil {
		return fmt.Errorf("stage previous binary: %w", err)
	}
	_, err = r.activate(ctx, files, p.Previous.SHA256, p)
	return err
}
