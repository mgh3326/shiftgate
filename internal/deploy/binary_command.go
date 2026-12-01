package deploy

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"syscall"
)

const BinaryCommandSupervisor = "__binary-command-supervisor"

const (
	binaryCommandNormal = "command"
	binaryCommandRecord = "record"
)

func (g *Gate) supervisedBinaryCommand(argv []string, lock *os.File, mode string) (*exec.Cmd, error) {
	prefix := g.binarySupervisorArgv
	if len(prefix) == 0 {
		executable, err := os.Executable()
		if err != nil {
			return nil, err
		}
		// Refer to the running inode on Linux. A unitless self-install
		// can replace the path before the installed version check.
		if runtime.GOOS == "linux" {
			const self = "/proc/self/exe"
			if _, err := os.Stat(self); err == nil {
				executable = self
			}
		}
		prefix = []string{executable, BinaryCommandSupervisor}
	}
	args := append(append([]string{}, prefix[1:]...), mode)
	cmd := exec.Command(prefix[0], append(args, argv...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.ExtraFiles = []*os.File{lock}
	return cmd, nil
}

// runSupervisedBinaryCommand signals the supervisor on cancellation. Using
// exec.Command without a context keeps WaitDelay from killing the supervisor
// while the child still holds the service transaction open.
func runSupervisedBinaryCommand(ctx context.Context, cmd *exec.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
	})
	defer stop()
	err := cmd.Wait()
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// RunBinaryCommandSupervisor runs before config loading. The caller's context
// is canceled on SIGTERM, including when the parent forwards a timeout.
func RunBinaryCommandSupervisor(ctx context.Context, args []string) int {
	if len(args) < 2 || (args[0] != binaryCommandNormal && args[0] != binaryCommandRecord) {
		return CodeUsage
	}
	const lockFD = 3
	lock := os.NewFile(lockFD, "binary service lock")
	defer lock.Close()
	if _, err := lock.Stat(); err != nil {
		return CodeFailed
	}
	syscall.CloseOnExec(lockFD)

	cmd := exec.CommandContext(ctx, args[1], args[2:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Cancel = func() error {
		if args[0] == binaryCommandRecord {
			return terminateRecordProcessGroup(cmd.Process.Pid)
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err := cmd.Run(); err != nil {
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
	return 0
}
