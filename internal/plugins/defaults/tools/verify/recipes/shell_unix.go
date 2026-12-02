//go:build !windows

package recipes

import (
	"os/exec"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Shell command of a recipe line
func shellCommand(command string) *exec.Cmd {
	return exec.Command(proc.Shell(), "-c", command)
}
