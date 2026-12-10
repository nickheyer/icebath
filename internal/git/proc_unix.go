//go:build !windows

package git

import (
	"os/exec"
	"syscall"
)

// group starts cmd in its own process group so cancellation kills the entire process tree.
func group(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
}

// nicely wraps git with nice -n 19 to yield CPU to interactive processes.
func nicely(git string) (string, []string) { return "nice", []string{"-n", "19", git} }

// lower is a no-op on Unix because nicely already lowers scheduling priority.
func lower(*exec.Cmd) {}
