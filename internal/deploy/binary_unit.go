package deploy

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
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
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	rc := 0
	if err := cmd.Run(); err != nil {
		rc = -1
		var exit *exec.ExitError
		if ctx.Err() == nil && errors.As(err, &exit) {
			rc = exit.ExitCode()
		}
	}
	r.logf("%s: hook %s: rc %d", r.bin.Name, name, rc)
	return rc
}

type binaryGateRefusal struct{ rc int }

func (e *binaryGateRefusal) Error() string { return fmt.Sprintf("gate rc %d", e.rc) }

func (r *binaryRun) runGate(ctx context.Context, p *state.BinaryIntent) *binaryGateRefusal {
	if rc := r.hook(ctx, p, "forward", "gate", r.bin.Hooks.Gate, 0); rc != 0 {
		return &binaryGateRefusal{rc}
	}
	return nil
}

func (r *binaryRun) gateResult(p *state.BinaryIntent, e *binaryGateRefusal) (*BinaryResult, error) {
	if e.rc == 3 {
		return r.result(FollowWaiting, p.Tag, "gate"), nil
	}
	return nil, fail(CodeFailed, "%s: %v", r.bin.Name, e)
}

func (r *binaryRun) finishGateRefusal(p *state.BinaryIntent) (*BinaryResult, error) {
	if p.GateExitCode == 0 {
		return nil, r.recoveryError("gate refusal is missing an exit code")
	}
	if err := r.abandonStage(p); err != nil {
		return nil, err
	}
	return r.gateResult(p, &binaryGateRefusal{rc: p.GateExitCode})
}

func (r *binaryRun) abandonStage(p *state.BinaryIntent) error {
	// A backup published by this attempt has the inode of its journaled
	// work file. Previously kept copies have no BackupWork in this intent.
	if p.BackupWork != nil && p.Previous != nil {
		if err := r.removeOwnedWork(&state.BinaryWork{Path: p.Previous.Path, Inode: p.BackupWork.Inode}); err != nil {
			return r.recoveryError("remove this attempt's kept copy: %v", err)
		}
		r.checkpoint(checkpointGateBackupRemoved)
	}
	for _, work := range []*state.BinaryWork{p.Staged, p.BackupWork} {
		if err := r.removeOwnedWork(work); err != nil {
			return r.recoveryError("remove operation files: %v", err)
		}
	}
	if err := r.syncInstallDir(); err != nil {
		return r.recoveryError("sync install directory before clearing intent: %v", err)
	}
	r.cur.Pending = nil
	if err := r.save(); err != nil {
		return r.recoveryError("clear intent: %v", err)
	}
	return nil
}

func (r *binaryRun) restartUnit(ctx context.Context, p *state.BinaryIntent, phase string) error {
	if rc := r.hook(ctx, p, phase, "restart", r.bin.Restart, 0); rc != 0 {
		return fmt.Errorf("restart rc %d", rc)
	}
	return nil
}

func (r *binaryRun) startAndVerify(ctx context.Context, p *state.BinaryIntent) error {
	// Equal bytes can skip the rename. Persist this point before restart so
	// recovery still knows that the service may have been restarted.
	p.SwitchComplete = true
	if err := r.saveIntent(p); err != nil {
		return err
	}
	if err := r.restartUnit(ctx, p, "forward"); err != nil {
		return r.restore(ctx, p, "start_failed", "8", "restart", err)
	}
	p.Phase = state.BinaryVerifying
	if err := r.saveIntent(p); err != nil {
		return err
	}
	r.checkpoint(checkpointVerifying)
	if failure := r.checkUnit(ctx, p, "forward"); failure != nil {
		return r.restore(ctx, p, failure.Reason, failure.Step, failure.Name, errors.New(failure.Detail))
	}
	return nil
}

type binaryUnitStatus struct {
	activeState string
	mainPID     int
}

func (r *binaryRun) readUnit(ctx context.Context) (binaryUnitStatus, error) {
	out, err := r.systemctlShow(ctx, "-p", "ActiveState", "-p", "MainPID")
	if err != nil {
		return binaryUnitStatus{}, err
	}
	return parseBinaryUnit(out)
}

func (r *binaryRun) readUnitInvocation(ctx context.Context) (string, error) {
	// InvocationID identifies the service activation even when Linux reuses a PID.
	out, err := r.systemctlShow(ctx, "-p", "InvocationID", "--all")
	if err != nil {
		return "", err
	}
	id, ok := strings.CutPrefix(strings.TrimSpace(out), "InvocationID=")
	if !ok {
		return "", errors.New("systemctl show did not return InvocationID")
	}
	if id == "" || id == "00000000000000000000000000000000" {
		return "", nil
	}
	if decoded, err := hex.DecodeString(id); err != nil || len(decoded) != 16 {
		return "", errors.New("systemctl show returned an invalid InvocationID")
	}
	return strings.ToLower(id), nil
}

func (r *binaryRun) systemctlShow(ctx context.Context, properties ...string) (string, error) {
	systemctl := r.Systemctl
	if systemctl == "" {
		systemctl = "systemctl"
	}
	var args []string
	if r.bin.Unit.Scope == "user" {
		args = append(args, "--user")
	}
	args = append(args, "show", r.bin.Unit.Name)
	args = append(args, properties...)
	cmd := exec.CommandContext(ctx, systemctl, args...)
	cmd.WaitDelay = time.Second
	var out versionOutput
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("systemctl show: %w", err)
	}
	if out.truncated {
		return "", errors.New("systemctl show output exceeded 64 KiB")
	}
	return out.text.String(), nil
}

func parseBinaryUnit(output string) (binaryUnitStatus, error) {
	status := binaryUnitStatus{mainPID: -1}
	for line := range strings.SplitSeq(output, "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "ActiveState":
			status.activeState = value
		case "MainPID":
			pid, err := strconv.Atoi(value)
			if err != nil || pid < 0 {
				return binaryUnitStatus{}, errors.New("systemctl show returned an invalid MainPID")
			}
			status.mainPID = pid
		}
	}
	if status.activeState == "" || status.mainPID < 0 {
		return binaryUnitStatus{}, errors.New("systemctl show did not return ActiveState and MainPID")
	}
	return status, nil
}

func (r *binaryRun) pinUnitPID(ctx context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		status, err := r.readUnit(ctx)
		if err != nil {
			return 0, err
		}
		if status.mainPID > 0 {
			return status.mainPID, nil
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
		return nil
	}
}

func (r *binaryRun) checkUnit(ctx context.Context, p *state.BinaryIntent, phase string) *state.BinaryFailure {
	pid, err := r.pinUnitPID(ctx)
	if err != nil {
		return &state.BinaryFailure{Reason: "health_failed", Step: "9", Name: "ready", Detail: err.Error()}
	}
	if rc := r.hook(ctx, p, phase, "ready", r.bin.Hooks.Ready, 0); rc != 0 {
		return &state.BinaryFailure{Reason: "health_failed", Step: "9", Name: "ready", Detail: fmt.Sprintf("ready rc %d", rc)}
	}
	status, err := r.readUnit(ctx)
	if err == nil && status.mainPID != pid {
		err = fmt.Errorf("MainPID changed from %d to %d", pid, status.mainPID)
	}
	if err != nil {
		return &state.BinaryFailure{Reason: "health_failed", Step: "9", Name: "ready", Detail: err.Error()}
	}
	if phase == "forward" {
		r.hook(ctx, p, phase, "after_ready", r.bin.Hooks.AfterReady, 0)
	}
	if len(r.bin.Hooks.Health) > 0 {
		if err := r.checkHealthWindow(ctx, p, phase, pid); err != nil {
			return &state.BinaryFailure{Reason: "health_failed", Step: "9", Name: "health", Detail: err.Error()}
		}
	}
	return nil
}

func (r *binaryRun) checkHealthWindow(ctx context.Context, p *state.BinaryIntent, phase string, pid int) error {
	w := r.bin.HealthWindow
	duration, interval := w.Duration.D(), w.Interval.D()
	end := time.Now().Add(duration)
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
		// Skip missed ticks if a hook takes longer than its interval. A
		// final sample still checks the PID at or after the window end.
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
