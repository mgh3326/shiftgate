package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mgh3326/shiftgate/internal/state"
)

func (r *binaryRun) hook(ctx context.Context, p *state.BinaryIntent, phase, name string, template []string, pid int, extra ...string) int {
	if len(template) == 0 {
		return 0
	}
	var previousTag, unit string
	if p.Previous != nil {
		previousTag = p.Previous.Tag
	}
	if r.bin.Unit != nil {
		unit = r.bin.Unit.Name
	}
	argv := r.binaryArgv(template, p.Candidate, p.OpID, phase, previousTag, append([]string{"{unit}", unit, "{pid}", strconv.Itoa(pid)}, extra...)...)
	// The operation's context already caps the time available to this hook.
	rc, _ := runHostCommand(ctx, argv, r.bin.Timeout.D(), nil, r.lock.File(), r.host.File())
	r.logf("%s: hook %s: rc %d", r.bin.Name, name, rc)
	return rc
}

// Gate phases for the {gate_phase} placeholder. The early check runs under
// the host lock before anything is installed and must not change state; the
// locked check is the authoritative one right before the switch.
const (
	gatePhaseEarly  = "early"
	gatePhaseLocked = "locked"
)

// gate runs hooks.gate for one of the two gate checks.
func (r *binaryRun) gate(ctx context.Context, p *state.BinaryIntent, gatePhase string) int {
	return r.hook(ctx, p, "forward", "gate", r.bin.Hooks.Gate, 0, "{gate_phase}", gatePhase)
}

type binaryGateRefusal int

func (e binaryGateRefusal) Error() string { return fmt.Sprintf("gate rc %d", e) }

func (r *binaryRun) authorizeSwitch(ctx context.Context, p *state.BinaryIntent) error {
	// A unit with stop and start ran the gate before it stopped; the stopped
	// service must not be asked again.
	if p.Phase == state.BinaryStarting && !r.bin.SplitLifecycle() {
		if rc := r.gate(ctx, p, gatePhaseLocked); rc != 0 {
			return binaryGateRefusal(rc)
		}
	}
	return nil
}

func (r *binaryRun) gateResult(p *state.BinaryIntent, rc int) (*BinaryResult, error) {
	if rc == 3 {
		return r.result(FollowWaiting, p.Tag, "gate"), nil
	}
	return nil, fail(CodeFailed, "%s: gate rc %d", r.bin.Name, rc)
}

func (r *binaryRun) finishGateRefusal(p *state.BinaryIntent) (*BinaryResult, error) {
	// Only remove the kept copy if this operation published it.
	if p.BackupWork != nil && p.Previous != nil {
		if err := r.removeOwnedWork(&state.BinaryWork{Path: p.Previous.Path, Inode: p.BackupWork.Inode}); err != nil {
			return nil, r.recoveryError("remove this attempt's kept copy: %v", err)
		}
	}
	if err := r.finish(context.Background(), p); err != nil {
		return nil, err
	}
	return r.gateResult(p, p.GateExitCode)
}

func (r *binaryRun) startAndVerify(ctx context.Context, p *state.BinaryIntent) error {
	p.SwitchComplete = true
	if err := r.saveIntent(p); err != nil {
		return err
	}
	if err := r.restartUnit(ctx, p, "forward"); err != nil {
		var failure binaryRestartFailure
		if errors.As(err, &failure) {
			step, _ := r.startStep()
			return r.rollbackUnitAfter(ctx, p, step, err)
		}
		return err
	}
	p.Phase = state.BinaryVerifying
	if err := r.saveIntent(p); err != nil {
		return err
	}
	r.checkpoint(checkpointVerifying)
	return r.verifyUnit(ctx, p)
}

type binaryRestartFailure int

func (e binaryRestartFailure) Error() string { return fmt.Sprintf("restart rc %d", e) }

func (r *binaryRun) restartUnit(ctx context.Context, p *state.BinaryIntent, phase string) error {
	if p.RestartDone {
		return nil
	}
	step, argv := r.startStep()
	if rc := r.hook(ctx, p, phase, step, argv, 0); rc != 0 {
		return binaryRestartFailure(rc)
	}
	r.checkpoint(checkpointRestartReturned)
	p.RestartDone = true
	if err := r.saveIntent(p); err != nil {
		return err
	}
	r.checkpoint(checkpointRestartSaved)
	return nil
}

type binaryUnitStatus struct {
	activeState string
	mainPID     int
}

func (r *binaryRun) readUnit(ctx context.Context) (binaryUnitStatus, error) {
	var args []string
	if r.bin.Unit.Scope == "user" {
		args = append(args, "--user")
	}
	args = append(args, "show", r.bin.Unit.Name, "-p", "ActiveState", "-p", "MainPID")
	cmd := exec.CommandContext(ctx, "systemctl", args...)
	cmd.WaitDelay = time.Second
	var out versionOutput
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return binaryUnitStatus{}, fmt.Errorf("systemctl show: %w", err)
	}
	if out.truncated {
		return binaryUnitStatus{}, errors.New("systemctl show output exceeded 64 KiB")
	}
	return parseBinaryUnit(out.text.String())
}

func parseBinaryUnit(output string) (binaryUnitStatus, error) {
	var status binaryUnitStatus
	var seenState, seenPID bool
	for line := range strings.SplitSeq(output, "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "ActiveState":
			if seenState {
				return binaryUnitStatus{}, errors.New("systemctl show repeated ActiveState")
			}
			seenState, status.activeState = true, value
		case "MainPID":
			if seenPID {
				return binaryUnitStatus{}, errors.New("systemctl show repeated MainPID")
			}
			pid, err := strconv.Atoi(value)
			if err != nil || pid < 0 {
				return binaryUnitStatus{}, errors.New("systemctl show returned an invalid MainPID")
			}
			seenPID, status.mainPID = true, pid
		}
	}
	if status.activeState == "" || !seenPID {
		return binaryUnitStatus{}, errors.New("systemctl show did not return ActiveState and MainPID")
	}
	return status, nil
}

func (r *binaryRun) pinUnitPID(ctx context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		status, err := r.readUnit(ctx)
		if err != nil || status.mainPID > 0 {
			return status.mainPID, err
		}
		if err := waitBinaryUnit(ctx, r.poll()); err != nil {
			return 0, fmt.Errorf("waiting for non-zero MainPID: %w", err)
		}
	}
}

func waitBinaryUnit(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

var errBinaryPIDChanged = errors.New("MainPID changed")

func (r *binaryRun) checkUnitPID(ctx context.Context, pid int) error {
	status, err := r.readUnit(ctx)
	if err == nil && status.mainPID != pid {
		return fmt.Errorf("%w from %d to %d", errBinaryPIDChanged, pid, status.mainPID)
	}
	return err
}

func (r *binaryRun) verifyUnit(ctx context.Context, p *state.BinaryIntent) error {
	pid, err := r.pinUnitPID(ctx)
	if err != nil {
		return r.rollbackUnitAfter(ctx, p, "main_pid", err)
	}
	if rc := r.hook(ctx, p, "forward", "ready", r.bin.Hooks.Ready, 0); rc != 0 {
		return r.rollbackUnitAfter(ctx, p, "ready", fmt.Errorf("ready rc %d", rc))
	}
	if err := r.checkUnitPID(ctx, pid); err != nil {
		return r.rollbackUnitAfter(ctx, p, "ready", err)
	}
	r.hook(ctx, p, "forward", "after_ready", r.bin.Hooks.AfterReady, 0)
	if len(r.bin.Hooks.Health) != 0 {
		if err := r.checkHealthWindow(ctx, p, "forward", pid); err != nil {
			return r.rollbackUnitAfter(ctx, p, "health", err)
		}
	}
	return nil
}

func (r *binaryRun) checkHealthWindow(ctx context.Context, p *state.BinaryIntent, phase string, pid int) error {
	w := r.bin.HealthWindow
	interval := w.Interval.D()
	end := time.Now().Add(w.Duration.D())
	checkStatus := func() error {
		status, err := r.readUnit(ctx)
		if err != nil {
			return err
		}
		if status.mainPID != pid {
			return fmt.Errorf("%w from %d to %d (unit is %s)", errBinaryPIDChanged, pid, status.mainPID, status.activeState)
		}
		if status.activeState != "active" {
			return fmt.Errorf("unit is %s with MainPID %d, want active with MainPID %d", status.activeState, status.mainPID, pid)
		}
		return nil
	}
	for next := time.Now(); ; {
		last := !next.Before(end)
		if err := checkStatus(); err != nil {
			return err
		}
		if rc := r.hook(ctx, p, phase, "health", r.bin.Hooks.Health, pid); rc != 0 {
			return fmt.Errorf("health rc %d", rc)
		}
		if last {
			return checkStatus()
		}
		next = next.Add(interval)
		// A slow sample can miss a tick. Sample at the window boundary regardless.
		if now := time.Now(); next.Before(now) {
			next = now.Add(interval - now.Sub(next)%interval)
		}
		if next.After(end) {
			next = end
		}
		if err := waitBinaryUnit(ctx, time.Until(next)); err != nil {
			return err
		}
	}
}

const (
	unitStop        = "stop"
	unitBeforeStart = "before_start"
	unitStart       = "start"
	unitRestore     = "restore"
	unitRestart     = "restart"
	unitPinPID      = "main_pid"
	unitReady       = "ready"
	unitCheckPID    = "check_pid"
	unitWindow      = "health"
)

// rollbackUnitAfter starts a rollback of the same operation. FailedStep keeps
// the forward failure even if recovery must report an intervening failure.
func (r *binaryRun) rollbackUnitAfter(ctx context.Context, p *state.BinaryIntent, step string, cause error) error {
	return r.beginUnitRollback(ctx, p, step, r.rollbackEntry(), cause)
}

func (r *binaryRun) beginUnitRollback(ctx context.Context, p *state.BinaryIntent, step, entry string, cause error) error {
	p.FailedStep = step
	p.StagedComplete = false
	if p.Staged != nil {
		p.RestoreFrom = &p.Staged.Inode
	}
	p.Phase, p.RollbackStep = state.BinaryRollingBack, entry
	p.RestartDone, p.BeforeStartDone = false, 0
	r.logf("%s: %s failed: %v", r.bin.Name, step, cause)
	if err := r.saveIntent(p); err != nil {
		return err
	}
	return r.resumeUnitRollback(ctx, p)
}

func (r *binaryRun) resumeUnitRollback(ctx context.Context, p *state.BinaryIntent) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.bin.Timeout.D())
	defer cancel()

	if p.Previous == nil {
		return r.failUnitRollback(ctx, p, "rollback_restore", unitRestore, errors.New("missing previous build"))
	}
	for replay := true; ; replay = false {
		step := p.RollbackStep
		if step == unitWindow {
			if r.bin.HealthWindow == nil {
				return r.recoveryError("saved rollback step health requires health_window")
			}
			if len(r.bin.Hooks.Health) == 0 {
				return r.recoveryError("saved rollback step health requires hooks.health")
			}
		}
		if wantsSplit := step == unitStop || step == unitBeforeStart || step == unitStart; (wantsSplit && !r.bin.SplitLifecycle()) ||
			(step == unitRestart && r.bin.SplitLifecycle()) {
			return r.recoveryError("saved rollback step %s does not match the configured stop and start or restart", step)
		}
		if replay && r.bin.SplitLifecycle() && (step == unitRestore || step == unitBeforeStart) {
			if err := r.reenterStopIfRunning(ctx, p); err != nil {
				return err
			}
			step = p.RollbackStep
		}
		// Stop and restore check their own state, so a replay needs no rewind.
		if replay && step != unitRestore && step != unitStop {
			if _, err := r.rewindUnitRollback(ctx, p); err != nil {
				return err
			}
			step = p.RollbackStep
		}
		r.checkpoint(binaryCheckpoint("rollback_" + step))
		var next string
		var err error
		failed := "rollback_health"
		switch step {
		case unitStop:
			next, failed = unitRestore, "rollback_stop"
			if err = ctx.Err(); err != nil {
				break
			}
			var status binaryUnitStatus
			if status, err = r.readUnit(ctx); err == nil && !status.stopped() {
				err = r.stopUnit(ctx, p, "rollback")
			}
		case unitRestore:
			next, failed = unitRestart, "rollback_restore"
			if r.bin.SplitLifecycle() {
				next = unitBeforeStart
			}
			if err = ctx.Err(); err == nil {
				err = r.restorePrevious(ctx, p)
			}
			if err == nil {
				err = ctx.Err()
			}
		case unitBeforeStart:
			next, failed = unitStart, "rollback_before_start"
			if err = ctx.Err(); err == nil {
				err = r.runBeforeStart(ctx, p, "rollback")
				var hookFailure binaryBeforeStartFailure
				if err != nil && !errors.As(err, &hookFailure) {
					return err // The hook returned 0, but its journal write failed.
				}
			}
		case unitRestart, unitStart:
			next, failed = unitPinPID, "rollback_"+step
			if p.RestartDone {
				break
			}
			if err = ctx.Err(); err != nil {
				break
			}
			if step == unitStart {
				// An active unit needs no start: a failed stop left it
				// running, or an earlier attempt already started it.
				var status binaryUnitStatus
				if status, err = r.readUnit(ctx); err != nil || status.activeState == "active" {
					break
				}
			}
			err = r.restartUnit(ctx, p, "rollback")
			var restartFailure binaryRestartFailure
			if err != nil && !errors.As(err, &restartFailure) {
				return err // The start happened, but its journal write failed.
			}
			if err == nil {
				err = ctx.Err()
			}
		case unitPinPID:
			next = unitReady
			p.RollbackPID, err = r.pinUnitPID(ctx)
		case unitReady:
			next = unitCheckPID
			if replay {
				err = r.checkUnitPID(ctx, p.RollbackPID)
			}
			if err == nil {
				if rc := r.hook(ctx, p, "rollback", "ready", r.bin.Hooks.Ready, 0); rc != 0 {
					err = fmt.Errorf("ready rc %d", rc)
				}
			}
		case unitCheckPID:
			if len(r.bin.Hooks.Health) != 0 {
				next = unitWindow
			}
			err = r.checkUnitPID(ctx, p.RollbackPID)
		case unitWindow:
			err = r.checkHealthWindow(ctx, p, "rollback", p.RollbackPID)
		default:
			return r.recoveryError("unknown rollback step %q", step)
		}
		if err != nil {
			if errors.Is(err, errBinaryPIDChanged) {
				// Stop this attempt. Recover must check readiness on the
				// replacement process before accepting its health.
				p.RollbackStep, p.RollbackPID = unitPinPID, 0
			}
			return r.failUnitRollback(ctx, p, failed, step, err)
		}
		if next == "" {
			rewound, err := r.finishUnitRollback(ctx, p)
			if !rewound {
				return err
			}
			continue
		}
		p.RollbackStep = next
		if err := r.saveIntent(p); err != nil {
			return err
		}
	}
}

func unitForwardFailure(failedStep string) (reason, step string) {
	switch failedStep {
	case unitStop:
		return "stop_failed", "8"
	case unitBeforeStart:
		return "before_start_failed", "8"
	case "interrupted":
		return "interrupted", "8"
	case unitRestart, unitStart, "switch":
		return "start_failed", "8"
	}
	return "health_failed", "9"
}

func (r *binaryRun) holdUnitFailure(p *state.BinaryIntent) string {
	reason, _ := unitForwardFailure(p.FailedStep)
	if p.NoHold {
		return reason
	}
	if hold := r.cur.Hold; hold == nil || hold.Tag != p.Tag || hold.Reason != reason {
		r.cur.Hold = &state.BinaryHold{Tag: p.Tag, Reason: reason, At: r.now()}
	}
	return reason
}

func (r *binaryRun) failUnitRollback(ctx context.Context, p *state.BinaryIntent, failed, step string, cause error) error {
	r.holdUnitFailure(p)
	var forward, rollback json.RawMessage
	var err error
	if !p.RecordHandled {
		forward = p.Record // Already saved by older forward implementations.
		if len(forward) == 0 {
			_, forwardStep := unitForwardFailure(p.FailedStep)
			forward, err = r.binaryRecordPayload(p, "failure", forwardStep, p.FailedStep)
			if err != nil {
				return r.recoveryError("encode forward failure record: %v", err)
			}
		}
		p.RecordHandled = true
	}
	if last := r.cur.LastOp; last == nil || last.OpID != p.OpID || last.Reason != failed || p.RollbackFailedStep != step {
		rollback, err = r.binaryRecordPayload(p, "failure", failed, step)
		if err != nil {
			return r.recoveryError("encode rollback failure record: %v", err)
		}
	}
	p.RollbackFailedStep = step
	r.cur.LastOp = &state.BinaryOp{OpID: p.OpID, Op: p.Op, Tag: p.Tag, Result: "failure", Reason: failed}
	if err := r.saveIntent(p); err != nil {
		return err
	}
	for _, payload := range []json.RawMessage{forward, rollback} {
		if len(payload) != 0 {
			r.records = append(r.records, binaryRecordAttempt{opID: p.OpID, payload: payload})
		}
	}
	return r.recoveryError("%s (%s): %v", failed, step, cause)
}

func (r *binaryRun) openRollbackFiles(ctx context.Context, path string) (binaryFiles, error) {
	if r.binaryRecheckOpen != nil {
		return r.binaryRecheckOpen(ctx, path, r.root)
	}
	return openBinaryFiles(ctx, path, r.root)
}

// rewindUnitRollback checks both bytes and context before using a saved
// cursor or committing the restored build.
func (r *binaryRun) rewindUnitRollback(ctx context.Context, p *state.BinaryIntent) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, r.recoveryError("check restored binary: %v", err)
	}
	path := p.InstallPath
	linkMatches := true
	if p.Target != "" {
		path = p.Previous.Path
		target, err := r.linkTarget()
		if err != nil {
			return false, r.recoveryError("check restored link: %v", err)
		}
		linkMatches = target == filepath.Base(path)
	}
	files, err := r.openRollbackFiles(ctx, path)
	if err != nil {
		return false, r.recoveryError("check restored binary: %v", err)
	}
	match := files.matches
	if p.Target != "" {
		match = files.matchesExecutable
	}
	matches, err := match(ctx, files.path, p.Previous.SHA256)
	if err != nil {
		return false, r.recoveryError("check restored binary: %v", err)
	}
	if err := ctx.Err(); err != nil {
		return false, r.recoveryError("check restored binary: %v", err)
	}
	if matches && linkMatches {
		return false, nil
	}
	p.RollbackStep, p.RestartDone, p.RollbackPID, p.BeforeStartDone = r.rollbackEntry(), false, 0, 0
	if err := r.saveIntent(p); err != nil {
		return false, err
	}
	return true, nil
}

func (r *binaryRun) finishUnitRollback(ctx context.Context, p *state.BinaryIntent) (rewound bool, err error) {
	rewound, err = r.rewindUnitRollback(ctx, p)
	if err != nil || rewound {
		return rewound, err
	}
	reason := r.holdUnitFailure(p)
	r.rememberBackup(p)
	if p.Target != "" {
		r.cur.InstalledTarget = filepath.Base(p.Previous.Path)
	}
	r.cur.Install(*p.Previous)
	p.Phase = state.BinaryRollbackFinalizing
	_, step := unitForwardFailure(p.FailedStep)
	if err := r.prepareRecord(ctx, p, "failure", reason, step, p.FailedStep); err != nil {
		return false, err
	}
	r.checkpoint(binaryCheckpoint(state.BinaryRollbackFinalizing))
	if err := r.finish(ctx, p); err != nil {
		return false, err
	}
	return false, fail(CodeFailed, "%s %s: %s at %s; previous binary restored", r.bin.Name, p.Tag, reason, p.FailedStep)
}
