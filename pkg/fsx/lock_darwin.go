//go:build darwin

package fsx

import (
	"os"

	"golang.org/x/sys/unix"
)

// lifeOf reports what macOS says about the process with the pid: whether it ended, and its start time in microseconds since 1970 from
// the kernel process table. A zombie counts as running here, because x/sys has no constant for the zombie state in the table
func lifeOf(pid int) (ended bool, start int64, known bool) {
	if processGone(pid) {
		return true, 0, false
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(info.Proc.P_pid) != pid {
		return false, 0, false
	}
	started := info.Proc.P_starttime
	return false, started.Sec*1_000_000 + int64(started.Usec), true
}

// namespace returns where this process's pids are unique on macOS, which has no pid namespaces: the boot session, which identifies this
// boot on this computer among all others. The id is empty when the session cannot be read. The second result is true because the boot
// session is always there to read
func namespace() (string, bool) {
	id, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil {
		return "", true
	}
	return id, true
}

// openRecord opens the lock file at path for a recorded lock, the way the other locks open theirs
func openRecord(path string) (*os.File, error) { return openLock(path) }

// discard removes the name at path after a dead holder's lock file. The inherited descriptor keeps the old file, which no process opens
// again
func discard(path string) error { return os.Remove(path) }
