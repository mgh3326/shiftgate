package deploy

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/mgh3326/shiftgate/internal/state"
)

func (r *binaryRun) hook(ctx context.Context, p *state.BinaryIntent, phase, name string, template []string, pid int) int {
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
	argv := r.binaryArgv(template, p.Candidate, p.OpID, phase, previousTag, "{unit}", unit, "{pid}", strconv.Itoa(pid))
	// The operation's context already caps the time available to this hook.
	rc, _ := runHostCommand(ctx, argv, r.bin.Timeout.D(), nil, r.lock.File(), r.host.File())
	r.logf("%s: hook %s: rc %d", r.bin.Name, name, rc)
	return rc
}

type binaryGateRefusal int

func (e binaryGateRefusal) Error() string { return fmt.Sprintf("gate rc %d", e) }

func (r *binaryRun) authorizeSwitch(ctx context.Context, p *state.BinaryIntent) error {
	if p.Phase == state.BinaryStarting {
		if rc := r.hook(ctx, p, "forward", "gate", r.bin.Hooks.Gate, 0); rc != 0 {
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
			return r.rollbackUnitAfter(ctx, p, "restart", err)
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
	if rc := r.hook(ctx, p, phase, "restart", r.bin.Restart, 0); rc != 0 {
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
	unitRestore  = "restore"
	unitRestart  = "restart"
	unitPinPID   = "main_pid"
	unitReady    = "ready"
	unitCheckPID = "check_pid"
	unitWindow   = "health"
)

// rollbackUnitAfter starts a rollback of the same operation. FailedStep keeps
// the forward failure even if recovery must report an intervening failure.
func (r *binaryRun) rollbackUnitAfter(ctx context.Context, p *state.BinaryIntent, step string, cause error) error {
	p.FailedStep = step
	p.StagedComplete = false
	if p.Staged != nil {
		p.RestoreFrom = &p.Staged.Inode
	}
	p.Phase, p.RollbackStep = state.BinaryRollingBack, unitRestore
	p.RestartDone = false
	if len(p.Record) != 0 {
		// Older versions recorded the forward failure before recovery.
		p.ForwardRecord = &state.BinarySavedRecord{Payload: p.Record, Handled: p.RecordHandled}
		p.Record, p.RecordHandled = nil, false
	}
	if err := r.journalUnitRollbackRecords(p); err != nil {
		return err
	}
	r.logf("%s: %s failed: %v", r.bin.Name, step, cause)
	return r.resumeUnitRollback(ctx, p)
}

func (r *binaryRun) resumeUnitRollback(ctx context.Context, p *state.BinaryIntent) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.bin.Timeout.D())
	defer cancel()

	if p.Previous == nil {
		if err := r.journalUnitRollbackRecords(p); err != nil {
			return err
		}
		return r.failUnitRollback(p, "rollback_restore", unitRestore, errors.New("missing previous build"))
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
		if replay {
			if step != unitRestore {
				if _, err := r.rewindUnitRollback(ctx, p); err != nil {
					return err
				}
				step = p.RollbackStep
			}
			// Preserve even a legacy intent verbatim when rechecking
			// fails. Migrate its payloads only after the check succeeds.
			if err := r.journalUnitRollbackRecords(p); err != nil {
				return err
			}
		}
		r.checkpoint(binaryCheckpoint("rollback_" + step))
		var next string
		var err error
		failed := "rollback_health"
		switch step {
		case unitRestore:
			next, failed = unitRestart, "rollback_restore"
			if err = ctx.Err(); err == nil {
				err = r.restorePrevious(ctx, p)
			}
			if err == nil {
				err = ctx.Err()
			}
		case unitRestart:
			next, failed = unitPinPID, "rollback_restart"
			if p.RestartDone {
				break
			}
			if err = ctx.Err(); err == nil {
				err = r.restartUnit(ctx, p, "rollback")
				var restartFailure binaryRestartFailure
				if err != nil && !errors.As(err, &restartFailure) {
					return err // The restart happened, but its journal write failed.
				}
				if err == nil {
					err = ctx.Err()
				}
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
			return r.failUnitRollback(p, failed, step, err)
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

// journalUnitRollbackRecords writes the forward failure exactly once per
// operation and adopts undelivered payloads from older rollback intents.
func (r *binaryRun) journalUnitRollbackRecords(p *state.BinaryIntent) error {
	if p.RollbackRecordsJournaled {
		return nil
	}
	if saved := p.ForwardRecord; saved != nil {
		if !saved.Handled {
			r.addPendingBinaryRecord(p.OpID, "forward/"+p.FailedStep, saved.Payload)
		}
	} else {
		_, step := unitForwardFailure(p.FailedStep)
		payload, err := r.binaryRecordPayload(p, "failure", step, p.FailedStep)
		if err != nil {
			return r.recoveryError("encode forward failure record: %v", err)
		}
		r.addPendingBinaryRecord(p.OpID, "forward/"+p.FailedStep, payload)
	}
	if !p.RecordHandled {
		step := p.RollbackFailedStep
		if step == "" {
			step = p.RollbackStep
		}
		r.addPendingBinaryRecord(p.OpID, "rollback/"+step, p.Record)
	}
	p.ForwardRecord, p.Record, p.RecordHandled = nil, nil, false
	p.RollbackRecordsJournaled = true
	return r.saveIntent(p)
}

func unitForwardFailure(failedStep string) (reason, step string) {
	if failedStep == "restart" || failedStep == "switch" {
		return "start_failed", "8"
	}
	return "health_failed", "9"
}

func (r *binaryRun) holdUnitFailure(p *state.BinaryIntent) string {
	reason, _ := unitForwardFailure(p.FailedStep)
	if hold := r.cur.Hold; hold == nil || hold.Tag != p.Tag || hold.Reason != reason {
		r.cur.Hold = &state.BinaryHold{Tag: p.Tag, Reason: reason, At: r.now()}
	}
	return reason
}

func (r *binaryRun) failUnitRollback(p *state.BinaryIntent, failed, step string, cause error) error {
	r.holdUnitFailure(p)
	if last := r.cur.LastOp; last == nil || last.OpID != p.OpID || last.Reason != failed || p.RollbackFailedStep != step {
		payload, err := r.binaryRecordPayload(p, "failure", failed, step)
		if err != nil {
			return r.recoveryError("encode rollback failure record: %v", err)
		}
		r.addPendingBinaryRecord(p.OpID, "rollback/"+step, payload)
	}
	p.RollbackFailedStep = step
	r.cur.LastOp = &state.BinaryOp{OpID: p.OpID, Op: p.Op, Tag: p.Tag, Result: "failure", Reason: failed}
	if err := r.saveIntent(p); err != nil {
		return err
	}
	r.checkpoint("rollback_failure_saved")
	return r.recoveryError("%s (%s): %v", failed, step, cause)
}

// rewindUnitRollback checks both bytes and context before using a saved
// cursor or committing the restored build.
func (r *binaryRun) rewindUnitRollback(ctx context.Context, p *state.BinaryIntent) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, r.recoveryError("check restored binary: %v", err)
	}
	open := r.binaryRecheckOpen
	if open == nil {
		open = openBinaryFiles
	}
	files, err := open(ctx, p.InstallPath, r.root)
	if err != nil {
		return false, r.recoveryError("check restored binary: %v", err)
	}
	matches, err := files.matches(ctx, files.path, p.Previous.SHA256)
	if err != nil {
		return false, r.recoveryError("check restored binary: %v", err)
	}
	if err := ctx.Err(); err != nil {
		return false, r.recoveryError("check restored binary: %v", err)
	}
	if matches {
		return false, nil
	}
	p.RollbackStep, p.RestartDone, p.RollbackPID = unitRestore, false, 0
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
	r.cur.Install(*p.Previous)
	r.cur.LastOp = &state.BinaryOp{OpID: p.OpID, Op: p.Op, Tag: p.Tag, Result: "failure", Reason: reason}
	p.Phase = state.BinaryRollbackFinalizing
	if err := r.saveIntent(p); err != nil {
		return false, err
	}
	r.checkpoint(binaryCheckpoint(state.BinaryRollbackFinalizing))
	if err := r.finish(ctx, p); err != nil {
		return false, err
	}
	return false, fail(CodeFailed, "%s %s: %s at %s; previous binary restored", r.bin.Name, p.Tag, reason, p.FailedStep)
}
