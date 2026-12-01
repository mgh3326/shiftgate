package deploy

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/mgh3326/shiftgate/internal/state"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == BinaryCommandSupervisor {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
		code := RunBinaryCommandSupervisor(ctx, os.Args[2:])
		stop()
		os.Exit(code)
	}
	os.Exit(m.Run())
}

func TestBinarySupervisorUsesRunningExecutableOnLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux /proc/self/exe behavior")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if os.Args[len(os.Args)-1] != "replaced-launch-path" {
		copy := filepath.Join(t.TempDir(), "shiftgate-test")
		content, err := os.ReadFile(executable)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(copy, content, 0o700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), copy, "-test.run=^TestBinarySupervisorUsesRunningExecutableOnLinux$",
			"--", "replaced-launch-path")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("replacement probe: %v\n%s", err, out)
		}
		return
	}

	replacement := executable + ".next"
	if err := os.WriteFile(replacement, []byte("#!/bin/sh\nexit 77\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, executable); err != nil {
		t.Fatal(err)
	}
	store := state.Store{Dir: filepath.Dir(executable)}
	lock, err := store.LockService("tool")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd, err := (&Gate{}).supervisedBinaryCommand(ctx, []string{"/bin/sh", "-c", "exit 23"}, lock.File(), binaryCommandNormal, 0)
	if err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	if err := runSupervisedBinaryCommand(ctx, cmd); !errors.As(err, &exit) || exit.ExitCode() != 23 {
		t.Fatalf("supervisor after executable replacement = %v, want hook exit 23", err)
	}
}
