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
	if g.Cfg.Binary(name) != nil {
		info, err := os.Stat(g.Store.Dir)
		if err != nil || !info.IsDir() {
			return nil, fail(CodeRecovery, "%s: state_dir must be provisioned for binaries: %s", name, g.Store.Dir)
		}
	}
	return g.runLockedBinary(ctx, name, func(r *binaryRun) (*BinaryResult, error) {
		return r.recoverBinary(ctx)
	})
}

func (r *binaryRun) recoverBinary(ctx context.Context) (*BinaryResult, error) {
	name := r.bin.Name
	p := r.cur.Pending
	if p != nil {
		if p.InstallPath != r.path {
			layout := "layout.file"
			if p.Target != "" {
				layout = "layout.symlink"
			}
			return nil, r.recoveryError("%s changed since op %s (recorded %q, configured %q)", layout, p.OpID, p.InstallPath, r.path)
		}
		if err := r.bin.Layout.Validate(); err != nil {
			if r.bin.Layout.Symlink == nil {
				return nil, r.recoveryError("layout.file parent: %v", err)
			}
			return nil, r.recoveryError("install layout: %v", err)
		}
		if (p.Target != "") != (r.bin.Layout.Symlink != nil) ||
			(p.Target != "" && (!config.ValidBinaryBasename(p.Target) || p.Target == filepath.Base(r.path))) {
			return nil, r.recoveryError("invalid target for saved install layout")
		}
		if id, err := hex.DecodeString(p.OpID); err != nil || len(id) != 8 {
			return nil, r.recoveryError("invalid operation ID %q", p.OpID)
		}
	}
	if r.bin.Unit == nil {
		if p != nil && p.Phase == state.BinaryRollingBack && p.FailedStep != "" {
			return nil, r.recoveryError("saved rollback step %s requires unit", p.RollbackStep)
		}
		pendingOp := ""
		if p != nil && !p.RecordHandled {
			pendingOp = p.OpID
		}
		r.retryRecords(ctx, name, pendingOp, r)
	}
	unitInProgress := p != nil && r.bin.Unit != nil
	if p == nil {
		canPrune := r.cur.LastOp != nil && r.cur.LastOp.Result == "success"
		symlink := r.bin.Layout.Symlink != nil
		if (len(r.cur.Kept) == 0 && !symlink) || ((r.bin.Unit != nil || symlink) && !canPrune) {
			return r.result("idle", r.cur.InstalledTag, ""), nil
		}
	}
	host, err := r.Store.LockHost(true, r.hostWait())
	if err != nil {
		return nil, lockErr(err)
	}
	r.host = host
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
	if p.Phase == state.BinaryStarting && p.GateExitCode != 0 {
		return r.finishGateRefusal(p)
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
	case state.BinaryStarting:
		if p.Target != "" {
			return nil, r.recoverSymlinkSwitch(ctx, p)
		}
		if unitInProgress && p.SwitchComplete {
			return nil, r.recoverUnitAfterSwitch(ctx, p)
		}
		sum, err := (binaryFiles{path: p.InstallPath, dir: r.root}).digest(p.InstallPath)
		if err != nil {
			return nil, r.recoveryError("identify installed file: %v", err)
		}
		if unitInProgress && sum == p.Candidate.SHA256 &&
			(p.Previous == nil || sum != p.Previous.SHA256 ||
				(p.Staged != nil && r.ownedInstallFile(p.InstallPath, &p.Staged.Inode))) {
			return nil, r.recoverUnitAfterSwitch(ctx, p)
		}
		if (p.Previous == nil && sum == "") || (p.Previous != nil && sum == p.Previous.SHA256) {
			return nil, r.recoverUnswitched(ctx, p)
		}
		if sum != p.Candidate.SHA256 {
			return nil, r.recoveryError("installed file matches neither side of the switch")
		}
		return nil, r.restore(ctx, p, errors.New("interrupted after switch"))
	case state.BinaryVerifying:
		if unitInProgress {
			return nil, r.recoverUnitAfterSwitch(ctx, p)
		}
		return nil, r.recoveryError("unknown phase %q", p.Phase)
	case state.BinaryRollingBack:
		if r.bin.Unit != nil {
			return nil, r.resumeUnitRollback(ctx, p)
		}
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

func (r *binaryRun) recoverSymlinkSwitch(ctx context.Context, p *state.BinaryIntent) error {
	name, err := r.linkTarget()
	if err != nil {
		return r.recoveryError("identify installed link: %v", err)
	}
	files := binaryFiles{path: r.path, dir: r.root}
	previous := p.Previous != nil && r.targetPath(name) == p.Previous.Path
	if name == p.Target && (!previous || p.SwitchComplete) {
		sum, err := files.digest(r.targetPath(name))
		if err != nil {
			return r.recoveryError("identify installed target: %v", err)
		}
		if sum != p.Candidate.SHA256 {
			return r.recoveryError("installed target failed checksum verification")
		}
		// The switch already happened. As in file layout, recover the
		// interrupted operation by restoring the previous installation.
		if r.bin.Unit != nil {
			return r.recoverUnitAfterSwitch(ctx, p)
		}
		return r.restore(ctx, p, errors.New("interrupted after switch"))
	}
	if previous {
		sum, err := files.digest(p.Previous.Path)
		if err != nil {
			return r.recoveryError("identify previous link target: %v", err)
		}
		if sum != p.Previous.SHA256 {
			return r.recoveryError("previous link target failed checksum verification")
		}
	}
	if previous || (p.Previous == nil && name == "") {
		return r.recoverUnswitched(ctx, p)
	}
	return r.recoveryError("installed link matches neither side of the switch")
}

// recoverUnswitched ends an interrupted attempt that switched nothing. If the
// unit may have been stopped, the unchanged build is started and verified
// first; exit 3 keeps the intent when that fails.
func (r *binaryRun) recoverUnswitched(ctx context.Context, p *state.BinaryIntent) error {
	cause := errors.New("switch interrupted")
	if p.Stop != "" {
		return r.rollbackUnswitched(ctx, p, "interrupted", cause)
	}
	return r.finishFailure(ctx, p, "interrupted", "8", "switch", cause)
}

func (r *binaryRun) recoverUnitAfterSwitch(ctx context.Context, p *state.BinaryIntent) error {
	step := p.FailedStep // Older intents may already record the forward failure.
	if step == "" {
		switch {
		case p.Phase == state.BinaryVerifying:
			step = "verifying"
		case p.SwitchComplete:
			step, _ = r.startStep()
		default:
			step = "switch"
		}
	}
	return r.rollbackUnitAfter(ctx, p, step, fmt.Errorf("interrupted in %s", p.Phase))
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
	if err := r.prepareRecord(ctx, p, "failure", reason, step, name); err != nil {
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
		if err := r.syncInstallDir(); err != nil {
			return r.recoveryError("sync install directory before rollback: %v", err)
		}
		// Retain the promoted inode before reserving a restore work file.
		p.StagedComplete = false
		if p.Staged != nil {
			p.RestoreFrom = &p.Staged.Inode
		}
	}
	p.Phase, p.RollbackStep = state.BinaryRollingBack, "restore"
	if err := r.saveIntent(p); err != nil {
		return err
	}
	if err := r.restorePrevious(ctx, p); err != nil {
		r.cur.Hold = &state.BinaryHold{Tag: p.Tag, Reason: "start_failed", At: r.now()}
		if saveErr := r.prepareRecord(ctx, p, "failure", "rollback_restore", "rollback_restore", "restore"); saveErr != nil {
			return r.recoveryError("restore failed (%v); save failure: %v", err, saveErr)
		}
		if !p.RecordHandled {
			if saveErr := r.deliverOrKeepRecord(context.WithoutCancel(ctx), r.bin.Name, p.OpID, p.Record, r); saveErr != nil {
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
	if p.Target != "" {
		return r.restoreLink(ctx, p)
	}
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
