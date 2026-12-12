//go:build !windows

package gateway

import (
	"context"
	"os/exec"
	"syscall"
)

// triageCommand builds the command that runs a triage script, which starts through its own shebang line. The script runs in its own
// process group, so a timeout ends the commands it started too.
func triageCommand(ctx context.Context, _ *Hosts, script string, args []string, _ map[string]string) (*exec.Cmd, error) {
	command := exec.CommandContext(ctx, script, args...)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		if err := syscall.Kill(-command.Process.Pid, syscall.SIGKILL); err != nil {
			return command.Process.Kill()
		}
		return nil
	}
	return command, nil
}
