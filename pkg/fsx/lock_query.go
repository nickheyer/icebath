//go:build !linux && !windows

package fsx

import (
	"os"

	"golang.org/x/sys/unix"
)

// lockedNow reports whether a process holds the lock on f, from a lock query to the kernel, which takes nothing. On macOS and the BSD
// systems flock and fcntl locks share one list, so the query sees a lock that another open file holds through flock, and icebath takes
// its locks through fcntl on AIX and Solaris. A query that the kernel refuses counts as held.
func lockedNow(f *os.File, _ string) bool {
	query := unix.Flock_t{Type: unix.F_RDLCK}
	if err := unix.FcntlFlock(f.Fd(), unix.F_GETLK, &query); err != nil {
		return true
	}
	return query.Type != unix.F_UNLCK
}
