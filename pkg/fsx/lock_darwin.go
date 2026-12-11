//go:build darwin

package fsx

import (
	"os"

	"golang.org/x/sys/unix"
)

// zombie is the kinfo_proc status of a process that exited and waits for its parent to reap it (SZOMB in sys/proc.h).
const zombie = 5

// lifeOf checks whether pid has exited (including zombies) and returns its kernel start time in microseconds since the Unix epoch.
func lifeOf(pid int) (ended bool, start int64, known bool) {
	if processGone(pid) {
		return true, 0, false
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(info.Proc.P_pid) != pid {
		return false, 0, false
	}
	if info.Proc.P_stat == zombie {
		return true, 0, false
	}
	started := info.Proc.P_starttime
	return false, started.Sec*1_000_000 + int64(started.Usec), true
}

// namespace returns the macOS boot session UUID, which scopes local PID uniqueness.
func namespace() (string, bool) {
	id, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil {
		return "", true
	}
	return id, true
}

// openRecord opens the lock file at path for recorded locking.
func openRecord(path string) (*os.File, error) { return openLock(path) }

// discard unlinks path so a new lock file can be created while any inherited descriptor retains the old inode.
func discard(path string) error { return os.Remove(path) }
