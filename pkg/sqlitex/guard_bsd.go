//go:build freebsd || netbsd || openbsd || dragonfly

package sqlitex

import (
	"errors"

	"golang.org/x/sys/unix"
)

// Guarded reports whether the guard can lock on this system, which the BSDs always allow through flock
func Guarded() bool { return true }

// ownNumbers finds the open descriptor numbers by probing every number. The BSDs list only the first three descriptors in /dev/fd unless
// fdescfs is mounted there, or a fixed set of entries whether open or not, so the folder can miss descriptors SQLite opened
func ownNumbers() ([]int, bool) { return guardProbed() }

// guardTargets lists the database file only. A flock covers a whole file, and the BSDs check it against the record locks SQLite takes,
// so a flock on the shared memory would refuse the log locks this process takes there for its own writes. The flock on the database
// still stops a closing process from taking an exclusive lock on the database, which it must take before it removes the log or the
// shared memory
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
