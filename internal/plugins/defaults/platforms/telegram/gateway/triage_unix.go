//go:build !windows

package gateway

import (
	"context"
	"os/exec"
)

// triageCommand builds the command that runs a triage script, which starts through its own shebang line.
func triageCommand(ctx context.Context, _ *Hosts, script string, args []string, _ map[string]string) (*exec.Cmd, error) {
	return exec.CommandContext(ctx, script, args...), nil
}
