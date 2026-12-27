package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mgh3326/shiftgate/internal/config"
	"github.com/mgh3326/shiftgate/internal/state"
)

type BinaryResult struct {
	Name   string `json:"service"`
	Action string `json:"action"`
	Reason string `json:"reason,omitempty"`
	Tag    string `json:"tag,omitempty"`
}

type binaryCheckpoint string

const (
	checkpointStaging         binaryCheckpoint = "staging"
	checkpointStarting        binaryCheckpoint = "starting"
	checkpointSwitched        binaryCheckpoint = "switched"
	checkpointRestartReturned binaryCheckpoint = "restart_returned"
	checkpointRestartSaved    binaryCheckpoint = "restart_saved"
	checkpointVerifying       binaryCheckpoint = "verifying"
	checkpointFinalizing      binaryCheckpoint = "finalizing"
	checkpointStageCreated    binaryCheckpoint = "stage_created"
	checkpointRestoreRenamed  binaryCheckpoint = "restore_renamed"

	checkpointStopping            binaryCheckpoint = "stopping"
	checkpointStopped             binaryCheckpoint = "stopped"
	checkpointBeforeStartReturned binaryCheckpoint = "before_start_returned"
	checkpointBeforeStartSaved    binaryCheckpoint = "before_start_saved"
)

type binaryRun struct {
	*Gate
	bin            *config.Binary
	cur            *state.BinaryState
	path           string
	root           installDirectory
	lock, host     *state.Lock
	records        []binaryRecordAttempt
	finalizeOp     string
	recordDeadline time.Time
	withDeadline   func(context.Context, time.Time) (context.Context, context.CancelFunc)
}

type binaryRecordAttempt struct {
	opID    string
	payload json.RawMessage
}

func (g *Gate) beginBinary(name string) (*binaryRun, *state.Lock, error) {
	bin := g.Cfg.Binary(name)
	if bin == nil {
		return nil, nil, fail(CodeConfig, "unknown binary %q", name)
	}
	lock, err := g.Store.LockService(name)
	if err != nil {
		return nil, nil, lockErr(err)
	}
	cur, err := g.Store.LoadBinary(name)
	if errors.Is(err, state.ErrNoState) {
		cur = &state.BinaryState{}
	} else if err != nil {
		_ = lock.Unlock()
		return nil, nil, fail(CodeFailed, "%v", err)
	}
	return &binaryRun{Gate: g, bin: bin, cur: cur, path: bin.Layout.Path(), lock: lock}, lock, nil
}

func (r *binaryRun) save() error { return r.Store.SaveBinary(r.bin.Name, r.cur) }

func (r *binaryRun) result(action, tag, reason string) *BinaryResult {
	return &BinaryResult{Name: r.bin.Name, Action: action, Tag: tag, Reason: reason}
}

func (r *binaryRun) checkpoint(point binaryCheckpoint) {
	if r.binaryCheckpoint != nil {
		r.binaryCheckpoint(point)
	}
}

func (r *binaryRun) adopt(ctx context.Context) error {
	if r.cur.InstalledTag != "" {
		return nil
	}
	path := r.path
	digest := binaryDigest
	var target string
	if r.bin.Layout.Symlink != nil {
		if err := r.openInstallDir(); err != nil {
			return err
		}
		defer r.root.Close()
		defer func() { r.root = nil }()
		var err error
		target, err = r.linkTarget()
		if err != nil || target == "" {
			return err
		}
		path = r.targetPath(target)
		digest = (binaryFiles{path: r.path, dir: r.root}).digest
	}
	sum, err := digest(path)
	if err != nil || sum == "" {
		if err == nil && target != "" {
			return fmt.Errorf("installed symlink target %q is missing", path)
		}
		return err
	}
	tag, err := r.version(ctx, state.BinaryRelease{Path: path}, "", "forward", "")
	if err != nil || tag == "" {
		return fmt.Errorf("cannot identify the installed version of %s", path)
	}
	r.cur.InstalledTarget = target
	r.cur.Install(state.BinaryRelease{Tag: tag, SHA256: sum})
	return r.save()
}

func (r *binaryRun) version(ctx context.Context, candidate state.BinaryRelease, opID, phase, previousTag string) (string, error) {
	argv := r.binaryArgv(r.bin.Version, candidate, opID, phase, previousTag)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.WaitDelay = time.Second
	var out versionOutput
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("version command: %w", err)
	}
	if out.truncated {
		return "", errors.New("version command output exceeded 64 KiB")
	}
	var tag string
	for line := range strings.SplitSeq(out.text.String(), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if !config.ValidReleaseTag(line) {
			continue
		}
		if tag != "" && line != tag {
			return "", errors.New("version command printed conflicting release tags")
		}
		tag = line
	}
	return tag, nil
}

func (r *binaryRun) binaryArgv(template []string, candidate state.BinaryRelease, opID, phase, previousTag string, extra ...string) []string {
	var commit string
	if candidate.Commit != nil {
		commit = *candidate.Commit
	}
	replacer := strings.NewReplacer(append([]string{
		"{candidate}", candidate.Path, "{path}", r.path,
		"{tag}", candidate.Tag, "{previous_tag}", previousTag,
		"{sha8}", commit[:min(8, len(commit))], "{sha12}", commit[:min(12, len(commit))],
		"{op_id}", opID, "{phase}", phase,
	}, extra...)...)
	argv := make([]string, len(template))
	for i, arg := range template {
		argv[i] = replacer.Replace(arg)
	}
	return argv
}

type versionOutput struct {
	text      strings.Builder
	truncated bool
}

func (w *versionOutput) Write(p []byte) (int, error) {
	const limit = 64 << 10
	n := min(len(p), limit-w.text.Len())
	w.truncated = w.truncated || n < len(p)
	_, _ = w.text.Write(p[:n])
	return len(p), nil
}

func (g *Gate) FollowBinary(ctx context.Context, name string) (*BinaryResult, error) {
	return g.runBinary(ctx, name, "follow", "")
}

func (g *Gate) DeployBinary(ctx context.Context, name, tag string) (*BinaryResult, error) {
	if !config.ValidReleaseTag(tag) {
		return nil, fail(CodeUsage, "--release %q must be vX.Y.Z", tag)
	}
	return g.runBinary(ctx, name, "deploy", tag)
}

func (g *Gate) RollbackBinary(ctx context.Context, name string) (*BinaryResult, error) {
	return g.runBinary(ctx, name, "rollback", "")
}

func (g *Gate) runBinary(ctx context.Context, name, op, tag string) (*BinaryResult, error) {
	return g.runLockedBinary(ctx, name, func(r *binaryRun) (*BinaryResult, error) {
		return r.runBinary(ctx, op, tag)
	})
}

func (g *Gate) runLockedBinary(ctx context.Context, name string, run func(*binaryRun) (*BinaryResult, error)) (*BinaryResult, error) {
	r, lock, err := g.beginBinary(name)
	if err != nil {
		return nil, err
	}
	result, err := func() (*BinaryResult, error) {
		defer lock.Unlock()
		defer func() { r.host.Unlock() }()
		return run(r)
	}()
	if r.bin.Unit == nil {
		return result, err
	}
	recordCtx, cancelRecord := r.recordContext(context.WithoutCancel(ctx))
	defer cancelRecord()
	ctx = recordCtx
	if len(r.records) == 0 {
		pendingOp := ""
		if p := r.cur.Pending; p != nil && !p.RecordHandled {
			pendingOp = p.OpID
		}
		g.retryRecords(ctx, name, pendingOp, nil)
	}
	for _, record := range r.records {
		if err := g.deliverOrKeepRecord(ctx, name, record.opID, record.payload); err != nil {
			r.logf("%s: drop record for op %s: %v", name, record.opID, err)
		}
	}
	if r.finalizeOp != "" {
		if clearErr := g.clearBinaryFinalization(name, r.finalizeOp); clearErr != nil {
			return nil, r.recoveryError("clear intent after record attempt: %v", clearErr)
		}
	}
	return result, err
}

func (g *Gate) clearBinaryFinalization(name, opID string) error {
	r, lock, err := g.beginBinary(name)
	if errors.Is(err, state.ErrLocked) {
		// Another recover may already have cleared the claim and let a
		// later operation take the lock. It now owns the journal.
		cur, loadErr := g.Store.LoadBinary(name)
		if loadErr == nil && !isClaimedBinaryFinalization(cur.Pending, opID) {
			return nil
		}
	}
	if err != nil {
		return err
	}
	defer lock.Unlock()
	if !isClaimedBinaryFinalization(r.cur.Pending, opID) {
		return nil
	}
	r.cur.Pending = nil
	return r.save()
}

func isClaimedBinaryFinalization(p *state.BinaryIntent, opID string) bool {
	return p != nil && p.OpID == opID && p.Phase == state.BinaryRollbackFinalizing && p.RecordHandled
}

func (r *binaryRun) runBinary(ctx context.Context, op, tag string) (*BinaryResult, error) {
	name := r.bin.Name
	var err error
	if p := r.cur.Pending; p != nil {
		return nil, r.recoveryError("unfinished %s (op %s, phase %s)", p.Op, p.OpID, p.Phase)
	}
	if r.bin.Unit == nil {
		r.retryRecords(ctx, name, "", r)
	}
	if hold := r.cur.ManualHold; op == "follow" && hold != nil {
		return r.result(FollowHeld, "", "manual: "+hold.Reason), nil
	}
	ctx, cancel := context.WithTimeout(ctx, r.bin.Timeout.D())
	defer cancel()
	if (op == "follow" || r.bin.Unit != nil || r.bin.Layout.Symlink != nil) && r.cur.InstalledTag != "" {
		if err := r.verifyInstalled(ctx); err != nil {
			return nil, fail(CodeFailed, "%s: drift: %v", name, err)
		}
	}
	if err := r.adopt(ctx); err != nil {
		return nil, err
	}

	if r.bin.Unit != nil && r.cur.InstalledTag == "" {
		return nil, fail(CodeFailed, "%s: unit requires an installed previous build", name)
	}

	var candidate state.BinaryRelease
	switch op {
	case "rollback":
		previous := r.cur.Previous()
		if previous == nil {
			return nil, fail(CodeFailed, "%s: no kept binary to roll back to", name)
		}
		candidate = *previous
	default:
		if op == "follow" {
			tag, err = r.latest(ctx)
			if err != nil {
				return nil, err
			}
			if tag == "" {
				return r.result(FollowWaiting, "", "bad_latest"), nil
			}
			if !newerRelease(tag, r.cur.InstalledTag) {
				return r.result(FollowUpToDate, tag, ""), nil
			}
		}
		if hold := r.cur.Hold; op == "follow" && hold != nil && hold.Tag == tag {
			return r.result(FollowHeld, tag, hold.Reason), nil
		}
		var reason string
		candidate, reason, err = r.candidate(ctx, tag)
		if err != nil {
			return nil, err
		}
		if reason != "" {
			return r.result(FollowWaiting, tag, reason), nil
		}
		if err := r.downloadCandidate(ctx, candidate); err != nil {
			return nil, err
		}
	}

	path := r.path
	p := &state.BinaryIntent{OpID: state.NewOpID(), Op: op, Tag: candidate.Tag, Candidate: candidate, InstallPath: path}
	if prev := r.cur.Installed(path); prev != nil {
		prev.Path = keptBinaryPath(path, prev.Tag, prev.SHA256)
		if r.bin.Layout.Symlink != nil {
			prev.Path = r.targetPath(r.cur.InstalledTarget)
		}
		p.Previous = prev
	}
	if layout := r.bin.Layout.Symlink; layout != nil {
		if op == "rollback" {
			p.Target = filepath.Base(candidate.Path)
		} else {
			p.Target = layout.Render(candidate.Tag, *candidate.Commit)
		}
		if !config.ValidBinaryBasename(p.Target) || p.Target == layout.Link {
			r.removeDownload(p)
			return nil, fail(CodeFailed, "%s: invalid rendered target %q", name, p.Target)
		}
	}
	if op != "rollback" {
		if err := r.checkVersion(ctx, p, candidate.Path); err != nil {
			return nil, r.finishFailure(ctx, p, "bad_version", "4", "version", err)
		}
	}
	// Preflight runs before the host lock (design table 2: step 5 preflight,
	// step 6 host lock), so it inherits only the service lock.
	for _, argv := range r.bin.Hooks.Preflight {
		rc := r.hook(ctx, p, "forward", "preflight", argv, 0)
		if rc == CodeLocked {
			// A busy host lock is a wait, not a failure: no hold, no failure notice (design table row 6).
			r.removeDownload(p)
			if op == "follow" {
				return r.result(FollowWaiting, p.Tag, "preflight"), nil
			}
			return nil, fail(CodeLocked, "%s %s: preflight: host lock busy", r.bin.Name, p.Tag)
		}
		if rc != 0 {
			return nil, r.finishFailure(ctx, p, "preflight_failed", "5", "preflight", fmt.Errorf("preflight rc %d", rc))
		}
	}
	host, err := r.Store.LockHost(true, r.hostWait())
	if err != nil {
		r.removeDownload(p)
		return nil, lockErr(err)
	}
	r.host = host
	if rc := r.gate(ctx, p, gatePhaseEarly); rc != 0 {
		r.removeDownload(p)
		return r.gateResult(p, rc)
	}
	return r.install(ctx, p)
}

func (r *binaryRun) checkVersion(ctx context.Context, p *state.BinaryIntent, path string) error {
	candidate := p.Candidate
	candidate.Path = path
	tag, err := r.version(ctx, candidate, p.OpID, "forward", r.cur.InstalledTag)
	if err != nil {
		return err
	}
	if tag != candidate.Tag {
		return fmt.Errorf("version command did not print %s", candidate.Tag)
	}
	return nil
}

func (r *binaryRun) install(ctx context.Context, p *state.BinaryIntent) (*BinaryResult, error) {
	f := binaryFiles{path: p.InstallPath}
	if err := r.openInstallDir(); err != nil {
		return nil, r.finishFailure(ctx, p, "stage_failed", "7", "staging", err)
	}
	defer r.root.Close()
	p.Phase = state.BinaryStaging
	if err := r.saveIntent(p); err != nil {
		return nil, err
	}
	r.checkpoint(checkpointStaging)

	if err := r.checkInstallDir(); err != nil {
		return nil, r.finishFailure(ctx, p, "stage_failed", "7", "staging", err)
	}
	activationPath := f.path
	if p.Target != "" {
		activationPath = r.targetPath(p.Target)
	}
	files, err := openBinaryFiles(ctx, activationPath, r.root)
	if err == nil {
		f = files
		if p.Target != "" {
			err = r.stageSymlink(ctx, f, p)
		} else {
			err = r.stage(ctx, f, p)
		}
	}
	if err != nil {
		return nil, r.finishFailure(ctx, p, "stage_failed", "7", "staging", err)
	}

	p.Phase = state.BinaryStarting
	if err := r.saveIntent(p); err != nil {
		return nil, err
	}
	r.checkpoint(checkpointStarting)
	if err := r.checkInstallDir(); err != nil {
		return nil, r.finishFailure(ctx, p, "start_failed", "8", "switch", err)
	}
	if r.bin.SplitLifecycle() {
		if result, err := r.stopForSwitch(ctx, p); result != nil || err != nil {
			return result, err
		}
	}
	var switched bool
	if p.Target != "" {
		switched, err = r.switchLink(ctx, f, p, p.Candidate.SHA256)
	} else {
		switched, err = r.activate(ctx, f, p.Candidate.SHA256, p)
	}
	var refusal binaryGateRefusal
	if errors.As(err, &refusal) {
		p.GateExitCode = int(refusal)
		if err := r.saveIntent(p); err != nil {
			return nil, err
		}
		return r.finishGateRefusal(p)
	}
	if err != nil && !switched {
		if r.bin.SplitLifecycle() {
			return nil, r.rollbackUnswitched(ctx, p, "switch", err)
		}
		return nil, r.finishFailure(ctx, p, "start_failed", "8", "switch", err)
	}
	if switched {
		r.checkpoint(checkpointSwitched)
	}
	if err == nil && r.bin.Unit == nil {
		if err := r.checkInstallDir(); err != nil {
			return nil, r.recoveryError("%v", err)
		}
		err = r.checkVersion(ctx, p, f.path)
	}
	if err != nil {
		if !switched {
			return nil, r.finishFailure(ctx, p, "start_failed", "8", "version", err)
		}
		if r.bin.Unit != nil {
			return nil, r.rollbackUnitAfter(ctx, p, "switch", err)
		}
		return nil, r.restore(ctx, p, err)
	}
	if err := r.syncInstallDir(); err != nil {
		if r.bin.Unit != nil {
			return nil, r.rollbackUnitAfter(ctx, p, "switch", err)
		}
		return nil, r.recoveryError("sync install directory: %v", err)
	}
	if r.bin.Unit != nil {
		if err := r.startAndVerify(ctx, p); err != nil {
			return nil, err
		}
	}
	r.rememberBackup(p)
	if p.Previous != nil && p.Op == "rollback" {
		r.cur.Hold = &state.BinaryHold{Tag: p.Previous.Tag, Reason: "rolled_back", At: r.now()}
	}
	if hold := r.cur.Hold; p.Op == "deploy" && hold != nil && hold.Tag == p.Tag {
		r.cur.Hold = nil
	}
	r.cur.InstalledTarget = p.Target
	r.cur.Install(p.Candidate)
	r.cur.Gate = nil
	p.Phase = state.BinaryFinalizing
	if err := r.prepareRecord(ctx, p, "success", "", "", ""); err != nil {
		return nil, r.recoveryError("save finalizing intent: %v", err)
	}
	r.checkpoint(checkpointFinalizing)
	if err := r.finish(ctx, p); err != nil {
		return nil, err
	}
	r.prune(ctx)
	return r.result(FollowDeployed, p.Tag, ""), nil
}

func (r *binaryRun) stage(ctx context.Context, files binaryFiles, p *state.BinaryIntent) error {
	if p.Op != "rollback" {
		files.download = r.downloadPath(p.Candidate.Tag)
	}
	previousSum := ""
	if p.Previous != nil {
		previousSum = p.Previous.SHA256
	}
	actual, err := files.digest(files.path)
	if err != nil {
		return err
	}
	if actual != previousSum {
		return errors.New("installed file does not match state")
	}
	if p.Op == "rollback" && (filepath.Dir(p.Candidate.Path) != filepath.Dir(files.path) ||
		!r.ownedInstallFile(p.Candidate.Path, p.Candidate.Inode)) {
		return fmt.Errorf("%w: %s", errForeignBinaryFile, p.Candidate.Path)
	}
	if p.Previous != nil {
		if err := r.keepBinary(ctx, files, p); err != nil {
			return err
		}
	}
	return r.ensureStaged(ctx, files, p, p.Candidate)
}

func (r *binaryRun) ensureStaged(ctx context.Context, files binaryFiles, p *state.BinaryIntent, target state.BinaryRelease) error {
	if ok, err := files.matches(ctx, files.path, target.SHA256); err != nil || ok {
		return err
	}
	kind := "stage"
	if p.Phase == state.BinaryRollingBack {
		kind = "restore"
	}
	path := binaryWorkPath(p, kind)
	if p.Staged != nil && p.Staged.Path == path {
		name := filepath.Base(path)
		inode, regular, err := r.root.Inode(name)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			return err
		case !regular || (p.Staged.Inode != (state.BinaryInode{}) && p.Staged.Inode != inode):
			return fmt.Errorf("%w: %s", errForeignBinaryFile, path)
		default:
			if p.StagedComplete {
				if ok, err := files.matchesCopy(ctx, target.Path, path, target.SHA256); err != nil || ok {
					return err
				}
			}
			// The durable reservation permits this same operation to
			// retry an exclusive create whose inode was never saved.
			if err := r.root.Remove(name); err != nil {
				return err
			}
			if err := r.syncInstallDir(); err != nil {
				return err
			}
		}
	}
	dst, err := r.createBinaryWork(p, path, true)
	if err != nil {
		return err
	}
	defer dst.Close()
	if err := files.copy(ctx, target.Path, dst, target.SHA256); err != nil {
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	if err := r.syncInstallDir(); err != nil {
		return err
	}
	p.StagedComplete = true
	return r.saveIntent(p)
}

func (r *binaryRun) rememberBackup(p *state.BinaryIntent) {
	prev := p.Previous
	if prev == nil || prev.Inode == nil || !r.ownedInstallFile(prev.Path, prev.Inode) {
		return
	}
	r.cur.Kept = slices.DeleteFunc(r.cur.Kept, func(kept state.BinaryRelease) bool { return kept.Path == prev.Path })
	r.cur.Kept = append([]state.BinaryRelease{*prev}, r.cur.Kept...)
}

func (r *binaryRun) prune(ctx context.Context) {
	if r.bin.Layout.Symlink != nil {
		r.pruneSymlink()
		return
	}
	if len(r.cur.Kept) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.bin.Timeout.D())
	defer cancel()
	files, err := openBinaryFiles(ctx, r.path, r.root)
	if err != nil {
		r.logf("%s: prune kept binaries: %v", r.bin.Name, err)
		return
	}
	remaining := make([]state.BinaryRelease, 0, len(r.cur.Kept))
	keptCount := 0
	for _, kept := range r.cur.Kept {
		isInstalled := kept.Tag == r.cur.InstalledTag && kept.SHA256 == r.cur.InstalledSHA256
		if !isInstalled && keptCount < *r.bin.Keep {
			keptCount++
			remaining = append(remaining, kept)
			continue
		}
		sum, err := files.digest(kept.Path)
		if err == nil && sum == "" {
			continue // already removed before a crash
		}
		if err == nil {
			var ok bool
			ok, err = files.matches(ctx, kept.Path, kept.SHA256)
			if err == nil && !ok {
				err = errors.New("kept file checksum or context changed")
			}
		}
		if err == nil {
			if r.ownedInstallFile(kept.Path, kept.Inode) {
				err = r.removeOwnedWork(&state.BinaryWork{Path: kept.Path, Inode: *kept.Inode})
			} else {
				err = fmt.Errorf("%w: %s", errForeignBinaryFile, kept.Path)
			}
		}
		if err != nil {
			r.logf("%s: prune %s: %v", r.bin.Name, kept.Path, err)
			remaining = append(remaining, kept)
		}
	}
	if len(remaining) != len(r.cur.Kept) {
		r.cur.Kept = remaining
		if err := r.save(); err != nil {
			r.logf("%s: persist pruned binaries: %v", r.bin.Name, err)
		}
	}
}

func (r *binaryRun) saveIntent(p *state.BinaryIntent) error {
	r.cur.Pending = p
	if err := r.save(); err != nil {
		return r.recoveryError("save %s intent: %v", p.Phase, err)
	}
	return nil
}

func (r *binaryRun) recoveryError(format string, args ...any) error {
	return fail(CodeRecovery, "%s: %s; run shiftgate recover %s", r.bin.Name, fmt.Sprintf(format, args...), r.bin.Name)
}

func (r *binaryRun) prepareRecord(ctx context.Context, p *state.BinaryIntent, outcome, reason, step, stepName string) error {
	r.cur.LastOp = &state.BinaryOp{OpID: p.OpID, Op: p.Op, Tag: p.Tag, Result: outcome, Reason: reason}
	if len(p.Record) == 0 && !p.RecordHandled {
		payload, err := r.binaryRecordPayload(p, outcome, step, stepName)
		if err != nil {
			return err
		}
		p.Record = payload
		if err := r.saveIntent(p); err != nil {
			return err
		}
		if outcome == "success" && p.Op != "rollback" && payload != nil {
			r.recordDeadline = time.Now().Add(r.Cfg.Record.Timeout.D())
			lookupCtx, cancel := r.deadlineContext(context.WithoutCancel(ctx), r.recordDeadline)
			prs, lookupReason := r.includedPRs(lookupCtx, p.Previous, p.Candidate.Commit)
			cancel()
			if lookupReason != "" {
				r.logf("%s: included_prs unavailable: %s", r.bin.Name, lookupReason)
			} else if len(prs) != 0 {
				var record deployRecord
				if err := json.Unmarshal(p.Record, &record); err != nil {
					return err
				}
				record.IncludedPRs = prs
				payload, err := json.Marshal(record)
				if err != nil {
					return err
				}
				previousPayload := p.Record
				p.Record = payload
				if err := r.saveIntent(p); err != nil {
					p.Record = previousPayload
					r.cur.Pending = p
					r.logf("%s: included_prs unavailable: could not persist lookup result", r.bin.Name)
				}
			}
			return nil
		}
	}
	return r.saveIntent(p)
}

func (r *binaryRun) binaryRecordPayload(p *state.BinaryIntent, outcome, step, stepName string) (json.RawMessage, error) {
	if r.Cfg.Record == nil || bool(r.bin.Record) {
		return nil, nil
	}
	record := deployRecord{
		Schema: "deploy-record/v0", Service: r.bin.Name, Target: r.Cfg.Record.Target,
		DeployedAt: r.now().Format(time.RFC3339Nano), Source: fmt.Sprintf("shiftgate %s op %s", p.Op, p.OpID),
		HeadSHA: p.Candidate.Commit, Release: &p.Tag, IncludedPRs: []string{}, Result: outcome,
	}
	if ref := releaseRef(&p.Candidate); ref != nil {
		record.DeployedRef = *ref
	} else {
		// A rollback can install an adopted kept file with only
		// local provenance. Name that file rather than a GitHub asset.
		record.DeployedRef = filepath.Base(p.Candidate.Path) + "@sha256:" + p.Candidate.SHA256
	}
	record.PreviousRef = releaseRef(p.Previous)
	if record.PreviousRef == nil && p.Previous != nil {
		ref := "local:" + filepath.Base(p.Previous.Path) + "@sha256:" + p.Previous.SHA256
		record.PreviousRef = &ref
	}
	if outcome == "failure" {
		record.FailedStep, record.FailedStepName = &step, &stepName
	}
	return json.Marshal(record)
}

func releaseRef(release *state.BinaryRelease) *string {
	if release == nil || release.Asset == nil || release.SHA256 == "" {
		return nil
	}
	ref := *release.Asset + "@sha256:" + release.SHA256
	return &ref
}

func (r *binaryRun) removeDownload(p *state.BinaryIntent) {
	if p.Op != "rollback" && config.ValidReleaseTag(p.Tag) {
		if err := removeSyncedFile(r.downloadPath(p.Tag)); err != nil {
			r.logf("%s: remove download: %v", r.bin.Name, err)
		}
	}
}

func (r *binaryRun) finish(ctx context.Context, p *state.BinaryIntent) error {
	if p.Target != "" && r.root != nil {
		if err := r.cleanLinkWork(p); err != nil {
			return r.recoveryError("remove operation link: %v", err)
		}
		if err := r.cleanSymlinkTarget(p); err != nil {
			return r.recoveryError("remove staged target: %v", err)
		}
	}
	for _, work := range []*state.BinaryWork{p.Staged, p.BackupWork} {
		if err := r.removeOwnedWork(work); err != nil {
			return r.recoveryError("remove operation files: %v", err)
		}
	}
	if r.root != nil {
		if err := r.syncInstallDir(); err != nil {
			return r.recoveryError("sync install directory before clearing intent: %v", err)
		}
	}
	r.removeDownload(p)
	attempt := !p.RecordHandled && len(p.Record) != 0
	if attempt && r.bin.Unit != nil && p.Phase == state.BinaryRollbackFinalizing {
		// Claim the saved R7 attempt before releasing the service lock.
		// Recovery can clear a claimed intent without sending it again.
		p.RecordHandled = true
		if err := r.saveIntent(p); err != nil {
			return err
		}
		r.records = append(r.records, binaryRecordAttempt{opID: p.OpID, payload: p.Record})
		r.finalizeOp = p.OpID
		return nil
	}
	if attempt && r.bin.Unit == nil {
		recordCtx, cancelRecord := r.recordContext(context.WithoutCancel(ctx))
		defer cancelRecord()
		if err := r.deliverOrKeepRecord(recordCtx, r.bin.Name, p.OpID, p.Record, r); err != nil {
			return r.recoveryError("persist failed record delivery: %v", err)
		}
	}
	r.cur.Pending = nil
	if err := r.save(); err != nil {
		return r.recoveryError("clear intent: %v", err)
	}
	if attempt && r.bin.Unit != nil {
		r.records = append(r.records, binaryRecordAttempt{opID: p.OpID, payload: p.Record})
	}
	return nil
}

func (r *binaryRun) recordContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if r.recordDeadline.IsZero() {
		return ctx, func() {}
	}
	return r.deadlineContext(ctx, r.recordDeadline)
}

func (r *binaryRun) deadlineContext(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	if r.withDeadline != nil {
		return r.withDeadline(ctx, deadline)
	}
	return context.WithDeadline(ctx, deadline)
}
