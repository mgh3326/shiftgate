package deploy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"syscall"
	"time"
)

const BinaryCommandSupervisor = "__binary-command-supervisor"

const (
	binaryCommandNormal  = "command"
	binaryCommandRecord  = "record"
	binaryCommandTimeout = 124
	recordStdinWaitDelay = 3 * time.Second
)

func binarySupervisorExecutable() (string, error) {
	if runtime.GOOS == "linux" {
		return "/proc/self/exe", nil
	}
	return os.Executable()
}

func (g *Gate) supervisedBinaryCommand(ctx context.Context, argv []string, lock *os.File, mode string, payloadSize int) (*exec.Cmd, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return nil, errors.New("binary command requires a deadline")
	}
	prefix := g.binarySupervisorArgv
	if len(prefix) == 0 {
		executable, err := binarySupervisorExecutable()
		if err != nil {
			return nil, err
		}
		prefix = []string{executable, BinaryCommandSupervisor}
	}
	args := append(append([]string{}, prefix[1:]...), mode, strconv.FormatInt(deadline.UnixNano(), 10), strconv.Itoa(payloadSize))
	cmd := exec.Command(prefix[0], append(args, argv...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.ExtraFiles = []*os.File{lock}
	return cmd, nil
}

// The supervisor enforces the deadline even if this parent dies. Forward
// explicit cancellation without killing the supervisor that holds the lock.
func runSupervisedBinaryCommand(ctx context.Context, cmd *exec.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() {
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
	})
	defer stop()
	err := cmd.Wait()
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// RunBinaryCommandSupervisor runs before config loading. The caller cancels
// its context on SIGTERM. The absolute deadline also bounds orphaned commands.
func RunBinaryCommandSupervisor(ctx context.Context, args []string) int {
	if len(args) < 4 || (args[0] != binaryCommandNormal && args[0] != binaryCommandRecord) {
		return CodeUsage
	}
	deadline, err := strconv.ParseInt(args[1], 10, 64)
	if err != nil {
		return CodeUsage
	}
	payloadSize, err := strconv.ParseInt(args[2], 10, 64)
	if err != nil || payloadSize < 0 {
		return CodeUsage
	}
	ctx, cancel := context.WithDeadline(ctx, time.Unix(0, deadline))
	defer cancel()

	const lockFD = 3
	lock := os.NewFile(lockFD, "binary service lock")
	defer lock.Close()
	if _, err := lock.Stat(); err != nil {
		return CodeFailed
	}
	syscall.CloseOnExec(lockFD)

	cmd := exec.CommandContext(ctx, args[3], args[4:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cleanup := commandGroupCleanup(cmd)
	cmd.Cancel = cleanup
	record := args[0] == binaryCommandRecord
	if record {
		input, err := readSupervisorPayload(ctx, payloadSize)
		if err != nil {
			return supervisorExitCode(ctx, err)
		}
		// Here, rather than in the parent, WaitDelay bounds the copy to
		// the recorder. The lock stays held through group cleanup.
		cmd.Stdin = bytes.NewReader(input)
		cmd.WaitDelay = recordStdinWaitDelay
	}
	if err := cmd.Start(); err != nil {
		return supervisorExitCode(ctx, err)
	}
	if record {
		return supervisorExitCode(ctx, waitRecordCommand(cmd, cleanup))
	}
	return supervisorExitCode(ctx, cmd.Wait())
}

func readSupervisorPayload(ctx context.Context, size int64) ([]byte, error) {
	type readResult struct {
		payload []byte
		err     error
	}
	done := make(chan readResult, 1)
	go func() {
		payload, err := io.ReadAll(io.LimitReader(os.Stdin, size))
		done <- readResult{payload, err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-done:
		if result.err != nil {
			return nil, result.err
		}
		if int64(len(result.payload)) != size {
			return nil, io.ErrUnexpectedEOF
		}
		return result.payload, nil
	}
}

func supervisorExitCode(ctx context.Context, err error) int {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return binaryCommandTimeout
	}
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if code := exit.ExitCode(); code >= 0 {
			return code
		}
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
	}
	return CodeFailed
}
