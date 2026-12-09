//go:build linux

package sqlitex

import (
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// guardFree reports whether a new lock owner could take an exclusive lock on the span in the file at path at this moment. A process
// closing the database must take that lock on the shared range before it removes the log. guardFree takes and gives back a write lock
// through a new open file description, which conflicts with this process's record locks and with the guard locks alike. Closing that
// description drops the record locks this process has on the file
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
