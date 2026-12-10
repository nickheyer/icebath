//go:build darwin

package sqlitex

import (
	"errors"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// Guarded reports whether WAL guard locking is supported on macOS via flock.
func Guarded() bool { return true }

// ownNumbers reads open descriptor numbers from /dev/fd, falling back to probing if unreadable.
func ownNumbers() ([]int, bool) {
	if numbers, ok := guardListed("/dev/fd"); ok {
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

// guardTargets locks only the main database file; a whole-file flock on SHM would block SQLite WAL locks.
func guardTargets() []guardTarget { return []guardTarget{guardDatabase} }

// guardTake acquires a shared flock on fd, returning (false, nil) if another process has a conflicting write lock.
func guardTake(fd int, _ guardSpan) (bool, error) {
	err := guardFlock(fd, unix.LOCK_SH|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

// guardGive releases the flock acquired by guardTake on fd.
func guardGive(fd int, _ guardSpan) error { return guardFlock(fd, unix.LOCK_UN) }

// guardFlock invokes flock on fd, retrying on EINTR.
func guardFlock(fd, how int) error {
	for {
		err := unix.Flock(fd, how)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
