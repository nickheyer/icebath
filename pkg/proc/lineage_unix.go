//go:build linux || darwin

package proc

import (
	"os"

	"golang.org/x/sys/unix"
)

// LineageKnown reports true because Linux and macOS support inspecting process parent chains.
func LineageKnown() bool {
	return true
}

// Descends reports whether pid equals ancestor or descends from it through live parent PIDs.
func Descends(pid, ancestor int) bool {
	if pid <= 0 || ancestor <= 0 {
		return false
	}
	for at, steps := pid, 0; steps < lineageMost; steps++ {
		if at == ancestor {
			return true
		}
		parent, ok := parentOf(at)
		if !ok || parent <= 0 || parent == at {
			return false
		}
		at = parent
	}
	return false
}

// Enclose is a no-op on Linux and macOS, where descendants are tracked through parent PIDs.
func Enclose() (Enclosure, error) {
	return ByParents, nil
}

// Started reports whether pid belongs to this process's tree. Processes launched through an
// external service manager or scheduler sit outside this process's tree.
func Started(pid int) bool {
	return pid != os.Getpid() && Descends(pid, os.Getpid())
}

// Seated reports whether pid runs on a controlling terminal with a live session leader on that
// terminal, returning the session leader PID. Daemons, scheduled jobs, and orphaned processes
// with no terminal return false.
func Seated(pid int) (anchor int, ok bool) {
	leader, ok := sessionLeader(pid)
	if !ok || !Descends(pid, leader) {
		return 0, false
	}
	return leader, true
}

// Session returns the POSIX session ID (SID) of pid, or false if the process does not exist.
func Session(pid int) (int, bool) {
	session, err := unix.Getsid(pid)
	return session, err == nil && session > 0
}
