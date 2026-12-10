//go:build !linux && !darwin && !windows

package fsx

import "os"

// lifeOf reports whether pid has exited. Process start times are not queried on this platform, so recycled PIDs appear live.
func lifeOf(pid int) (ended bool, start int64, known bool) { return processGone(pid), 0, false }

// namespace returns the local hostname to scope PID uniqueness across machines, jails, or zones.
func namespace() (string, bool) {
	host, err := os.Hostname()
	if err != nil {
		return "", true
	}
	return host, true
}

// openRecord opens the lock file at path for recorded locking.
func openRecord(path string) (*os.File, error) { return openLock(path) }

// discard unlinks path so a new lock file can be created while any inherited descriptor retains the old inode.
func discard(path string) error { return os.Remove(path) }
