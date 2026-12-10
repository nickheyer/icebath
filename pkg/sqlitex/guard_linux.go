//go:build linux

package sqlitex

import (
	"errors"
	"io"
	"os"
	"strconv"
	"sync/atomic"

	"golang.org/x/sys/unix"
	"modernc.org/sqlite"
)

// shmDeadMan is the shared-memory byte offset SQLite uses to detect active WAL clients.
const shmDeadMan = 128

// OFD probe states for tracking kernel support for open file description locks.
const (
	ofdUntried int32 = iota
	ofdWorks
	ofdRefused
)

// guardMemory targets the SHM dead-man byte on Linux.
var guardMemory = guardTarget{suffix: "-shm", span: guardSpan{start: shmDeadMan, length: 1}}

// guardOFD caches whether the kernel accepts F_OFD_SETLK.
var guardOFD atomic.Int32

// Guarded reports whether OFD guard locking is supported by the kernel.
func Guarded() bool { return guardOFD.Load() != ofdRefused }

// ownNumbers reads open descriptor numbers from /proc/self/fd, falling back to probing if /proc is unavailable.
func ownNumbers() ([]int, bool) {
	if numbers, ok := guardListed("/proc/self/fd"); ok {
		return numbers, true
	}
	return guardProbed()
}

// guardListed parses numeric descriptor entries from dir.
func guardListed(dir string) ([]int, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	out := make([]int, 0, len(entries))
	for _, entry := range entries {
		if fd, err := strconv.Atoi(entry.Name()); err == nil {
			out = append(out, fd)
		}
	}
	return out, true
}

// guardTargets returns the database and SHM targets, omitting the database if the SQLite driver already uses OFD locks.
func guardTargets() []guardTarget {
	if sqlite.OFDLockingEnabled() {
		return []guardTarget{guardMemory}
	}
	return []guardTarget{guardDatabase, guardMemory}
}

// guardTake acquires a shared OFD lock on span via fd, returning (false, nil) on lock contention or unsupported kernels.
func guardTake(fd int, span guardSpan) (bool, error) {
	if guardOFD.Load() == ofdRefused {
		return false, nil
	}
	lock := unix.Flock_t{Type: unix.F_RDLCK, Whence: io.SeekStart, Start: span.start, Len: span.length}
	err := guardFcntl(fd, unix.F_OFD_SETLK, &lock)
	switch {
	case err == nil:
		guardOFD.CompareAndSwap(ofdUntried, ofdWorks)
		return true, nil
	case errors.Is(err, unix.EAGAIN), errors.Is(err, unix.EACCES):
		return false, nil
	case errors.Is(err, unix.EINVAL) && guardOFD.CompareAndSwap(ofdUntried, ofdRefused):
		return false, nil
	}
	return false, err
}

// guardGive releases the OFD lock on span via fd.
func guardGive(fd int, span guardSpan) error {
	lock := unix.Flock_t{Type: unix.F_UNLCK, Whence: io.SeekStart, Start: span.start, Len: span.length}
	return guardFcntl(fd, unix.F_OFD_SETLK, &lock)
}
