//go:build !windows

package proc

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// Exit code of a finished process, the negated number of the signal that ended one a signal ended
func ExitCode(state *os.ProcessState) int {
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return -int(status.Signal())
	}
	return state.ExitCode()
}

// Keeps a child from opening a console window of its own, which only Windows gives it
func HideWindow(*exec.Cmd) {}

// Whether no process with the pid runs, signal zero asking without sending anything: one this process may not signal still runs
func Gone(pid int) bool {
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}
