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

// shmDeadMan is the byte in the shared memory file that every process using the log keeps locked shared. A process that locks it alone is
// the first process there and clears the file
const shmDeadMan = 128

// ofdUntried, ofdWorks and ofdRefused record how the kernel answered the first open file description lock: not asked yet, the lock
// works, or the kernel has no such lock
const (
	ofdUntried int32 = iota
	ofdWorks
	ofdRefused
)

// guardMemory is the dead-man byte in the shared memory, which Linux locks beside the database
var guardMemory = guardTarget{suffix: "-shm", span: guardSpan{start: shmDeadMan, length: 1}}

// guardOFD keeps the answer to the first open file description lock in this process
var guardOFD atomic.Int32

// Guarded reports whether the guard can lock on this system. Linux has open file description locks from kernel 3.15. A kernel that refuses
// the first one turns the guard off for the rest of the process
func Guarded() bool { return guardOFD.Load() != ofdRefused }

// ownNumbers lists the open descriptor numbers from /proc/self/fd, then by probing every number when /proc is not mounted
func ownNumbers() ([]int, bool) {
	if numbers, ok := guardListed("/proc/self/fd"); ok {
		return numbers, true
	}
	return guardProbed()
}

// guardListed reads the descriptor numbers from a folder that lists one entry for each open descriptor. False when the folder can't be read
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

// guardTargets lists the files to lock: the database and its shared memory. The database drops out when the process has switched the
// driver to open file description locks for databases. Those locks already outlast a close elsewhere, and a guard lock on the same
// description would merge with the lock SQLite has there and remove it on release. The shared memory keeps record locks in every mode
func guardTargets() []guardTarget {
	if sqlite.OFDLockingEnabled() {
		return []guardTarget{guardMemory}
	}
	return []guardTarget{guardDatabase, guardMemory}
}

// guardTake locks the span shared through the open file description behind fd. It returns false without an error when a writer
// elsewhere has the range, or when the kernel has no open file description locks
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

// guardGive unlocks the span the guard locked through the open file description behind fd
func guardGive(fd int, span guardSpan) error {
	lock := unix.Flock_t{Type: unix.F_UNLCK, Whence: io.SeekStart, Start: span.start, Len: span.length}
	return guardFcntl(fd, unix.F_OFD_SETLK, &lock)
}
