package deploy

import (
	"context"
	"errors"
	"fmt"

	"github.com/mgh3326/shiftgate/internal/state"
)

// A unit with stop and start commands is switched while it is down:
//
//	gate, stop, before_start hooks, switch, start, then step 9 as for restart.
//
// The journal marks stop (stopping, stopped), each before_start hook that
// returned 0 (BeforeStartDone) and the switch (SwitchComplete). A failure
// before the switch starts the unchanged build (rollbackUnswitched); one
// after it runs the rollback with the same stop, restore, before_start and
// start steps.

// startStep names the command that brings the unit up after the switch.
func (r *binaryRun) startStep() (string, []string) {
	if r.bin.SplitLifecycle() {
		return unitStart, r.bin.Start
	}
	return unitRestart, r.bin.Restart
}

// rollbackEntry is the first step of a rollback that must undo a switch.
func (r *binaryRun) rollbackEntry() string {
	if r.bin.SplitLifecycle() {
		return unitStop
	}
	return unitRestore
}

// stopped reports whether the old build is down: systemd calls the unit
// inactive or failed (a crash, or a non-zero exit on SIGTERM) and no main
// process is left. Every other state needs a stop.
func (s binaryUnitStatus) stopped() bool {
	return (s.activeState == "inactive" || s.activeState == "failed") && s.mainPID == 0
}

// stopForSwitch runs the authoritative gate and takes the unit down, then runs
// the before_start hooks. Nothing is switched when it returns an error.
func (r *binaryRun) stopForSwitch(ctx context.Context, p *state.BinaryIntent) (*BinaryResult, error) {
	if rc := r.hook(ctx, p, "forward", "gate", r.bin.Hooks.Gate, 0); rc != 0 {
		p.GateExitCode = rc
		if err := r.saveIntent(p); err != nil {
			return nil, err
		}
		return r.finishGateRefusal(p)
	}
	p.Stop = state.BinaryStopping
	if err := r.saveIntent(p); err != nil {
		return nil, err
	}
	r.checkpoint(checkpointStopping)
	if err := r.stopUnit(ctx, p, "forward"); err != nil {
		return nil, r.rollbackUnswitched(ctx, p, unitStop, err)
	}
	p.Stop = state.BinaryStopped
	if err := r.saveIntent(p); err != nil {
		return nil, err
	}
	r.checkpoint(checkpointStopped)
	if err := r.runBeforeStart(ctx, p, "forward"); err != nil {
		var failure binaryBeforeStartFailure
		if errors.As(err, &failure) {
			return nil, r.rollbackUnswitched(ctx, p, unitBeforeStart, err)
		}
		return nil, err
	}
	return nil, nil
}

// stopUnit runs the stop command and requires the unit to be stopped after it.
func (r *binaryRun) stopUnit(ctx context.Context, p *state.BinaryIntent, phase string) error {
	if rc := r.hook(ctx, p, phase, unitStop, r.bin.Stop, 0); rc != 0 {
		return fmt.Errorf("stop rc %d", rc)
	}
	status, err := r.readUnit(ctx)
	if err != nil {
		return err
	}
	if !status.stopped() {
		return fmt.Errorf("unit is %s with MainPID %d after stop, want inactive or failed with MainPID 0", status.activeState, status.mainPID)
	}
	return nil
}

// reenterStopIfRunning keeps restore and before_start on a stopped unit when a
// rollback resumes: a reboot or a person can have brought the unit back, and a
// dump of a running service is not the dump H5 asks for. A running unit sends
// the rollback back to its stop step.
func (r *binaryRun) reenterStopIfRunning(ctx context.Context, p *state.BinaryIntent) error {
	status, err := r.readUnit(ctx)
	if err != nil {
		return r.failUnitRollback(ctx, p, "rollback_"+p.RollbackStep, p.RollbackStep, err)
	}
	if status.stopped() {
		return nil
	}
	p.RollbackStep, p.BeforeStartDone = unitStop, 0
	return r.saveIntent(p)
}

type binaryBeforeStartFailure struct {
	index, rc int
}

func (e binaryBeforeStartFailure) Error() string {
	return fmt.Sprintf("before_start[%d] rc %d", e.index, e.rc)
}

// runBeforeStart runs the hooks that have not returned 0 yet, in order. Each
// rc 0 is journaled, so a replay of the same operation continues after it. A
// hook whose rc 0 was not journaled runs again with the same {op_id}. A
// binaryBeforeStartFailure is a hook failure; any other error is the journal's.
func (r *binaryRun) runBeforeStart(ctx context.Context, p *state.BinaryIntent, phase string) error {
	for p.BeforeStartDone < len(r.bin.Hooks.BeforeStart) {
		argv := r.bin.Hooks.BeforeStart[p.BeforeStartDone]
		if rc := r.hook(ctx, p, phase, unitBeforeStart, argv, 0); rc != 0 {
			return binaryBeforeStartFailure{index: p.BeforeStartDone, rc: rc}
		}
		r.checkpoint(checkpointBeforeStartReturned)
		p.BeforeStartDone++
		if err := r.saveIntent(p); err != nil {
			return err
		}
		r.checkpoint(checkpointBeforeStartSaved)
	}
	return nil
}

// rollbackUnswitched ends a failed attempt whose switch never happened: the
// unit may be down, so the unchanged build is started and verified before the
// intent is cleared. It is the rollback without its stop, restore and before_start.
func (r *binaryRun) rollbackUnswitched(ctx context.Context, p *state.BinaryIntent, step string, cause error) error {
	// A changed install directory or a foreign file is not the release's fault:
	// as for a plain file (filesystem contract A), the attempt sets no hold.
	p.NoHold = errors.Is(cause, errInstallDirChanged) || errors.Is(cause, errForeignBinaryFile)
	return r.beginUnitRollback(ctx, p, step, unitStart, cause)
}
