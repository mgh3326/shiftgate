package deploy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mgh3326/shiftgate/internal/config"
	"github.com/mgh3326/shiftgate/internal/state"
)

type deployRecord struct {
	ApprovalRef    *string  `json:"approval_ref"`
	DeployedAt     string   `json:"deployed_at"`
	DeployedRef    string   `json:"deployed_ref"`
	FailedStep     *string  `json:"failed_step"`
	FailedStepName *string  `json:"failed_step_name"`
	HeadSHA        *string  `json:"head_sha"`
	IncludedPRs    []string `json:"included_prs"`
	JobID          *string  `json:"job_id"`
	PreviousRef    *string  `json:"previous_ref"`
	Release        *string  `json:"release"`
	Result         string   `json:"result"`
	Schema         string   `json:"schema"`
	Service        string   `json:"service"`
	Source         string   `json:"source"`
	Target         string   `json:"target"`
}

// finishRecorded runs after the last state write, including any follow hold.
func (g *Gate) finishRecorded(ctx context.Context, ss *session, operation string) {
	ss.release()
	for _, swap := range ss.records {
		recordCtx := ctx
		if ctx.Err() != nil {
			recordCtx = context.WithoutCancel(ctx)
		}
		if err := g.sendRecord(recordCtx, ss.svc, swap, operation); err != nil {
			reason := strings.NewReplacer("\n", " ", "\r", " ").Replace(err.Error())
			g.logf("%s: record command failed (the operation result stands): %s", ss.svc.Name, reason)
		}
	}
}

func (g *Gate) sendRecord(ctx context.Context, svc *config.Service, swap state.SwapRecord, operation string) error {
	if bool(svc.Record) || g.Cfg.Record == nil {
		return nil
	}
	hook := g.Cfg.Record
	_, commandErr := exec.LookPath(hook.Command[0])
	record := deployRecord{
		Schema: "deploy-record/v0", Service: swap.Service, Target: hook.Target,
		DeployedAt:  swap.Time.UTC().Format(time.RFC3339Nano),
		DeployedRef: svc.Image + "@" + swap.ToDigest,
		Source:      fmt.Sprintf("shiftgate %s op %s", operation, swap.OpID),
		IncludedPRs: []string{}, Result: "success",
	}
	if swap.Result != "ok" {
		record.Result, record.FailedStep = "failure", &swap.Result
		if swap.Error != "" {
			record.FailedStepName = &swap.Error
		}
	}

	labelCtx, cancelLabels := context.WithTimeout(ctx, hook.Timeout.D())
	head, headErr := g.imageRevision(labelCtx, record.DeployedRef)
	record.HeadSHA = head
	var previousErr error
	if swap.FromDigest != "" {
		record.PreviousRef, previousErr = g.imageRevision(labelCtx, svc.Image+"@"+swap.FromDigest)
	}
	cancelLabels()

	payload, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err := g.deliverOrKeepRecordAfterError(ctx, svc.Name, swap.OpID, payload, commandErr, nil); err != nil {
		return err
	}
	if headErr != nil || previousErr != nil {
		return fmt.Errorf("could not read an image revision label")
	}
	return nil
}

func runRecordCommand(ctx context.Context, hook *config.Record, payload []byte) error {
	commandCtx, cancelCommand := context.WithTimeout(ctx, hook.Timeout.D())
	defer cancelCommand()
	readyRead, readyWrite, err := os.Pipe()
	if err != nil {
		return err
	}
	defer readyRead.Close()
	commandArgs := append([]string{"-c", recordCommandWrapper, "shiftgate-record", hook.Command[0]}, hook.Command[1:]...)
	cmd := exec.CommandContext(commandCtx, "/bin/sh", commandArgs...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.ExtraFiles = []*os.File{readyWrite}
	ready := make(chan struct{})
	var readyErr error
	cleanup := commandGroupCleanup(cmd)
	cmd.Cancel = func() error {
		<-ready
		if readyErr != nil {
			return readyErr
		}
		return cleanup()
	}
	cmd.Stdin = bytes.NewReader(payload)
	cmd.WaitDelay = recordStdinWaitDelay
	go func() {
		var signal [1]byte
		_, readyErr = io.ReadFull(readyRead, signal[:])
		close(ready)
	}()
	if err := cmd.Start(); err != nil {
		readyWrite.Close()
		return err
	}
	readyWrite.Close()
	if err := waitRecordCommand(cmd, cleanup); err != nil {
		if commandCtx.Err() != nil {
			if errors.Is(commandCtx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("timed out after %s", hook.Timeout.D())
			}
			return commandCtx.Err()
		}
		return err
	}
	return nil
}

func (g *Gate) runRecordHook(ctx context.Context, hook *config.Record, payload []byte, lock *os.File) error {
	if lock == nil {
		return runRecordCommand(ctx, hook, payload)
	}
	commandCtx, cancel := context.WithTimeout(ctx, hook.Timeout.D())
	defer cancel()

	cmd, err := g.supervisedBinaryCommand(commandCtx, hook.Command, lock, binaryCommandRecord, len(payload))
	if err != nil {
		return err
	}
	cmd.Stdin = bytes.NewReader(payload)
	err = runSupervisedBinaryCommand(commandCtx, cmd)
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("timed out after %s", hook.Timeout.D())
	}
	return err
}

const recordCommandWrapper = `
trap 'while :; do sleep 1; done' TERM
printf x >&3
exec 3>&-
"$@"
exit $?
`

func commandGroupCleanup(cmd *exec.Cmd) func() error {
	return sync.OnceValue(func() error {
		return terminateRecordProcessGroup(cmd.Process.Pid)
	})
}

func waitRecordCommand(cmd *exec.Cmd, cleanup func() error) error {
	err := cmd.Wait()
	if cleanupErr := cleanup(); cleanupErr != nil {
		return errors.Join(err, fmt.Errorf("terminate record process group: %w", cleanupErr))
	}
	return err
}

func terminateRecordProcessGroup(pid int) error {
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	} else if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	deadline := time.Now().Add(2 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for time.Now().Before(deadline) {
		if err := syscall.Kill(-pid, 0); errors.Is(err, syscall.ESRCH) {
			return nil
		} else if err != nil {
			return err
		}
		<-ticker.C
	}
	if err := syscall.Kill(-pid, 0); errors.Is(err, syscall.ESRCH) {
		return nil
	} else if err != nil {
		return err
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

var revisionRE = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

func (g *Gate) imageRevision(ctx context.Context, ref string) (*string, error) {
	image, err := g.Docker.ImageInfo(ctx, ref)
	if err != nil || !revisionRE.MatchString(image.Revision) {
		return nil, err
	}
	return &image.Revision, nil
}
