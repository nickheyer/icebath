package fsx

import (
	"errors"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

// flock maps a BSD advisory lock operation onto a whole-file POSIX record lock, because AIX has no flock: LOCK_UN releases,
// LOCK_EX takes a write lock, and LOCK_NB returns at once instead of waiting. It retries when a signal interrupts it.
func flock(f *os.File, how int) error {
	lock := unix.Flock_t{Type: unix.F_WRLCK, Whence: 0}
	if how&unix.LOCK_UN != 0 {
		lock.Type = unix.F_UNLCK
	}
	cmd := unix.F_SETLKW
	if how&unix.LOCK_NB != 0 {
		cmd = unix.F_SETLK
	}
	for {
		err := unix.FcntlFlock(f.Fd(), cmd, &lock)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EINTR) {
			return &fs.PathError{Op: "flock", Path: f.Name(), Err: err}
		}
	}
}
