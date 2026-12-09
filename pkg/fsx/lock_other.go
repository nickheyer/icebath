//go:build !linux && !darwin && !windows

package fsx

import "os"

// lifeOf reports whether the process with the pid ended. This code does not read a start time on these systems, so a pid that another
// process took over still counts as the holder, and the lock stays until that process ends
func lifeOf(pid int) (ended bool, start int64, known bool) { return processGone(pid), 0, false }

// namespace returns where this process's pids are unique: the computer, by its host name, because this code does not read a pid
// namespace or a boot on these systems. A jail or a zone has its own host name, which keeps its pids apart too. The id is empty when the
// name cannot be read
func namespace() (string, bool) {
	host, err := os.Hostname()
	if err != nil {
		return "", true
	}
	return host, true
}

// openRecord opens the lock file at path for a recorded lock, the way the other locks open theirs
func openRecord(path string) (*os.File, error) { return openLock(path) }

// discard removes the name at path after a dead holder's lock file. The inherited descriptor keeps the old file, which no process opens
// again
func discard(path string) error { return os.Remove(path) }
