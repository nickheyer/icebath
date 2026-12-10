//go:build !windows

package command

import (
	"context"
	"os/exec"
	"syscall"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// shell builds a shell command in its own session/process group so cancellation kills all child processes.
func shell(ctx context.Context, line string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, proc.Shell(), "-c", line)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	return cmd
}

// run executes cmd directly; process-group cancellation is handled via cmd.Cancel.
func run(cmd *exec.Cmd) error { return cmd.Run() }
