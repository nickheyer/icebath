package git

import (
	"os/exec"

	"golang.org/x/sys/windows"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// group hides the console window and terminates the entire process tree on cancellation.
func group(cmd *exec.Cmd) {
	proc.HideWindow(cmd)
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP
	cmd.Cancel = func() error { return proc.KillTree(cmd) }
}

// nicely returns git unchanged on Windows, where priority is lowered via CreationFlags.
func nicely(git string) (string, []string) { return git, nil }

// lower sets BELOW_NORMAL_PRIORITY_CLASS so cmd yields CPU to interactive processes.
func lower(cmd *exec.Cmd) {
	cmd.SysProcAttr.CreationFlags |= windows.BELOW_NORMAL_PRIORITY_CLASS
}
