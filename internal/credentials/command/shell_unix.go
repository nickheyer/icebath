//go:build !windows

package command

import (
	"context"
	"os/exec"
	"syscall"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// shell creates a shell command for line in a new session so it has no controlling terminal for interactive prompts.
func shell(ctx context.Context, line string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, proc.Shell(), "-c", line)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd
}
