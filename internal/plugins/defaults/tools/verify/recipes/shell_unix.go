//go:build !windows

package recipes

import (
	"os/exec"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// shellCommand builds an exec.Cmd that runs command via the user shell.
func shellCommand(command string) *exec.Cmd {
	return exec.Command(proc.Shell(), "-c", command)
}
