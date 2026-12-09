//go:build !windows

package command

import (
	"context"
	"os/exec"
	"syscall"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// The system shell running the line, leading a session and process group of its own: it has no terminal to ask at, so a command that
// would ask there fails at once rather than waiting, and stopping it when ctx ends kills the whole group, every process the line started
// that stayed in it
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

// Runs the command to its end, which a group of its own needs nothing more for
func run(cmd *exec.Cmd) error { return cmd.Run() }
