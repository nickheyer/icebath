//go:build darwin

package sqlitex

import (
	"errors"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// Guarded reports whether the guard can lock on this system, which macOS always allows through flock
func Guarded() bool { return true }

// ownNumbers lists the open descriptor numbers from /dev/fd, which on macOS lists every open descriptor in the process that reads it,
// then by probing every number when that folder can't be read
func ownNumbers() ([]int, bool) {
	if numbers, ok := guardListed("/dev/fd"); ok {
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

// guardTargets lists the database file only. A flock covers a whole file, and macOS checks it against the record locks SQLite takes, so a
// flock on the shared memory would refuse the log locks this process takes there for its own writes. The flock on the database still
// stops a closing process from taking an exclusive lock on the database, which it must take before it removes the log or the shared
// memory
func guardTargets() []guardTarget { return []guardTarget{guardDatabase} }

// guardTake takes a shared flock on the file through the open file description behind fd. It returns false without an error when a
// process has a write lock somewhere in the file
func guardTake(fd int, _ guardSpan) (bool, error) {
	err := guardFlock(fd, unix.LOCK_SH|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

// guardGive drops the flock the guard took through the open file description behind fd
func guardGive(fd int, _ guardSpan) error { return guardFlock(fd, unix.LOCK_UN) }

// guardFlock runs one flock call on the descriptor, again when a signal interrupts it
func guardFlock(fd, how int) error {
	for {
		err := unix.Flock(fd, how)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
