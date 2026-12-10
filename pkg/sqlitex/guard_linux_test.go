//go:build linux

package sqlitex

import (
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// guardFree reports whether an exclusive OFD lock can be acquired on span in path without conflict.
func guardFree(path string, span guardSpan) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	fd := int(f.Fd())
	lock := unix.Flock_t{Type: unix.F_WRLCK, Whence: io.SeekStart, Start: span.start, Len: span.length}
	err = guardFcntl(fd, unix.F_OFD_SETLK, &lock)
	switch {
	case errors.Is(err, unix.EAGAIN), errors.Is(err, unix.EACCES):
		return false, nil
	case err != nil:
		return false, err
	}
	lock.Type = unix.F_UNLCK
	return true, guardFcntl(fd, unix.F_OFD_SETLK, &lock)
}
