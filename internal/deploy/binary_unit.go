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

func (r *binaryRun) failUnitStep(ctx context.Context, p *state.BinaryIntent, reason, step, name string, cause error) error {
	p.FailedStep = name
	if err := r.prepareRecord(p, "failure", reason, step, name); err != nil {
		return r.recoveryError("%s: save failure: %v", name, err)
	}
	if !p.RecordHandled {
		if err := r.deliverOrKeepRecord(context.WithoutCancel(ctx), r.bin.Name, p.OpID, p.Record, r); err != nil {
			return r.recoveryError("%s: persist failed record delivery: %v", name, err)
		}
		p.RecordHandled = true
		if err := r.saveIntent(p); err != nil {
			return err
		}
	}
	return r.recoveryError("%s failed in %s: %v", name, p.Phase, cause)
}

func (r *binaryRun) startAndVerify(ctx context.Context, p *state.BinaryIntent) error {
	p.SwitchComplete = true
	if err := r.saveIntent(p); err != nil {
		return err
	}
	if err := r.restartUnit(ctx, p, "forward"); err != nil {
		return err
	}
	p.Phase = state.BinaryVerifying
	if err := r.saveIntent(p); err != nil {
		return err
	}
	return r.verifyUnit(ctx, p, "forward")
}

func (r *binaryRun) restartUnit(ctx context.Context, p *state.BinaryIntent, phase string) error {
	if p.RestartDone {
		return nil
	}
	if rc := r.hook(ctx, p, phase, "restart", r.bin.Restart, 0); rc != 0 {
		return r.failUnitStep(ctx, p, "start_failed", "8", "restart", fmt.Errorf("restart rc %d", rc))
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

func (r *binaryRun) verifyUnit(ctx context.Context, p *state.BinaryIntent, phase string) error {
	pid, err := r.pinUnitPID(ctx)
	if err != nil {
		return r.failUnitStep(ctx, p, "health_failed", "9", "main_pid", err)
	}
	if rc := r.hook(ctx, p, phase, "ready", r.bin.Hooks.Ready, 0); rc != 0 {
		return r.failUnitStep(ctx, p, "health_failed", "9", "ready", fmt.Errorf("ready rc %d", rc))
	}
	status, err := r.readUnit(ctx)
	if err == nil && status.mainPID != pid {
		err = fmt.Errorf("MainPID changed from %d to %d", pid, status.mainPID)
	}
	if err != nil {
		return r.failUnitStep(ctx, p, "health_failed", "9", "ready", err)
	}
	r.hook(ctx, p, phase, "after_ready", r.bin.Hooks.AfterReady, 0)
	if len(r.bin.Hooks.Health) != 0 {
		if err := r.checkHealthWindow(ctx, p, phase, pid); err != nil {
			return r.failUnitStep(ctx, p, "health_failed", "9", "health", err)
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
		if status.activeState != "active" || status.mainPID != pid {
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
