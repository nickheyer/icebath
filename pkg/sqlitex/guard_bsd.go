//go:build freebsd || netbsd || openbsd || dragonfly

package sqlitex

import (
	"errors"

	"golang.org/x/sys/unix"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Guarded reports whether WAL guard locking is supported on BSD via flock.
func Guarded() bool { return true }

// ownNumbers reads open descriptor numbers from /dev/fd when fdescfs is mounted, falling back to probing otherwise.
func ownNumbers() ([]int, bool) {
	switch fsx.MountKind("/dev/fd") {
	case "fdescfs", "fdesc":
		if numbers, ok := guardListed("/dev/fd"); ok {
			return numbers, true
		}
	}
	return guardProbed()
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
