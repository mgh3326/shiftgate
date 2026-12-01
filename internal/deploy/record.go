package deploy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
		if err := g.sendRecord(context.WithoutCancel(ctx), ss.svc, swap, operation); err != nil {
			reason := strings.NewReplacer("\n", " ", "\r", " ").Replace(err.Error())
			g.logf("%s: record command failed (the operation result stands): %s", ss.svc.Name, reason)
		}
	}
}

func (g *Gate) sendRecord(ctx context.Context, svc *config.Service, swap state.SwapRecord, operation string) error {
	hook := g.Cfg.Record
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
	commandCtx, cancelCommand := context.WithTimeout(ctx, hook.Timeout.D())
	defer cancelCommand()
	cmd := exec.CommandContext(commandCtx, hook.Command[0], hook.Command[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return terminateRecordProcessGroup(cmd.Process.Pid)
	}
	cmd.Stdin = bytes.NewReader(payload)
	cmd.WaitDelay = 3 * time.Second
	if err := cmd.Run(); err != nil {
		if commandCtx.Err() != nil {
			return fmt.Errorf("timed out after %s", hook.Timeout.D())
		}
		return err
	}
	if headErr != nil || previousErr != nil {
		return fmt.Errorf("could not read an image revision label")
	}
	return nil
}

func terminateRecordProcessGroup(pid int) error {
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	time.Sleep(2 * time.Second)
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
