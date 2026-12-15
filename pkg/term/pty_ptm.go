//go:build netbsd || openbsd

package term

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// native allocates a PTY through /dev/ptm.
func native() (ends, bool) {
	ptm, err := open("/dev/ptm")
	if err != nil {
		return ends{}, false
	}
	defer unix.Close(ptm)
	// /dev/ptm returns master and slave fds without O_CLOEXEC, so hold ForkLock until CloseOnExec
	// is set to prevent a forked child from inheriting the slave and delaying EOF.
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	e, err := ptmPair(ptm)
	if err != nil {
		return ends{}, false
	}
	unix.CloseOnExec(e.master)
	unix.CloseOnExec(e.slave)
	return e, true
}
