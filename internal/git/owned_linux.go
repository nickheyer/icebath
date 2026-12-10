package git

import (
	"os/exec"
	"syscall"
)

// owned sets Pdeathsig so the child process exits if the calling OS thread terminates.
func owned(cmd *exec.Cmd) {
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
}
