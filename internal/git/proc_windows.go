package git

import (
	"os/exec"

	"golang.org/x/sys/windows"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// group hides the console window for cmd.
func group(cmd *exec.Cmd) {
	proc.HideWindow(cmd)
}

// nicely returns git unchanged on Windows, where priority is lowered via CreationFlags.
func nicely(git string) (string, []string) { return git, nil }

// lower sets BELOW_NORMAL_PRIORITY_CLASS so cmd yields CPU to interactive processes.
func lower(cmd *exec.Cmd) {
	cmd.SysProcAttr.CreationFlags |= windows.BELOW_NORMAL_PRIORITY_CLASS
}
