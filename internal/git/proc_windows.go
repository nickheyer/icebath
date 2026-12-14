package git

import (
	"context"
	"os/exec"
	"strconv"
	"time"

	"golang.org/x/sys/windows"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// group hides the console window and terminates the entire process tree on cancellation.
func group(cmd *exec.Cmd) {
	proc.HideWindow(cmd)
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := proc.Helper(ctx, nil, "taskkill", "/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F").Run(); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
}

// nicely returns git unchanged on Windows, where priority is lowered via CreationFlags.
func nicely(git string) (string, []string) { return git, nil }

// lower sets BELOW_NORMAL_PRIORITY_CLASS so cmd yields CPU to interactive processes.
func lower(cmd *exec.Cmd) {
	cmd.SysProcAttr.CreationFlags |= windows.BELOW_NORMAL_PRIORITY_CLASS
}
