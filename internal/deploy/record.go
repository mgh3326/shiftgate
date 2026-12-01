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

func runRecordCommand(ctx context.Context, hook *config.Record, payload []byte, inherited ...*os.File) error {
	_, err := runHostCommand(ctx, hook.Command, hook.Timeout.D(), bytes.NewReader(payload), inherited...)
	return err
}

func runRecordHook(ctx context.Context, hook *config.Record, payload []byte, run *binaryRun) error {
	if run == nil {
		return runRecordCommand(ctx, hook, payload)
	}
	host := run.host
	if host == nil {
		// A retry or pre-staging failure can deliver a record before the
		// install takes the host lock. Hold it for the hook in that case.
		var err error
		host, err = run.Store.LockHost(true, run.hostWait())
		if err != nil {
			return lockErr(err)
		}
		defer host.Unlock()
	}
	return runRecordCommand(ctx, hook, payload, run.lock.File(), host.File())
}

// runHostCommand uses a process group so cancellation reaches descendants,
// with stdout and stderr discarded by os/exec.
func runHostCommand(ctx context.Context, argv []string, timeout time.Duration, stdin io.Reader, inherited ...*os.File) (int, error) {
	commandCtx, cancelCommand := context.WithTimeout(ctx, timeout)
	defer cancelCommand()
	readyRead, readyWrite, err := os.Pipe()
	if err != nil {
		return 127, err
	}
	defer readyRead.Close()
	commandArgs := append([]string{"-c", hostCommandWrapper, "shiftgate-host-command"}, argv...)
	cmd := exec.CommandContext(commandCtx, "/bin/sh", commandArgs...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.ExtraFiles = append([]*os.File{readyWrite}, inherited...)
	ready := make(chan struct{})
	var readyErr error
	cmd.Cancel = func() error {
		<-ready
		if readyErr != nil {
			return readyErr
		}
		return terminateRecordProcessGroup(cmd.Process.Pid)
	}
	cmd.Stdin = stdin
	cmd.WaitDelay = 3 * time.Second
	go func() {
		var signal [1]byte
		_, readyErr = io.ReadFull(readyRead, signal[:])
		close(ready)
	}()
	if err := cmd.Start(); err != nil {
		readyWrite.Close()
		return 127, err
	}
	readyWrite.Close()
	if err := cmd.Wait(); err != nil {
		if errors.Is(err, exec.ErrWaitDelay) {
			if cleanupErr := terminateRecordProcessGroup(cmd.Process.Pid); cleanupErr != nil {
				return 1, fmt.Errorf("terminate record process group after stdin wait: %w", cleanupErr)
			}
		}
		if commandCtx.Err() != nil {
			if errors.Is(commandCtx.Err(), context.DeadlineExceeded) {
				return 124, fmt.Errorf("timed out after %s", timeout)
			}
			return 1, commandCtx.Err()
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), err
		}
		return 1, err
	}
	return 0, nil
}

const hostCommandWrapper = `
trap 'while :; do sleep 1; done' TERM
printf x >&3
exec 3>&-
"$@"
exit $?
`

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
