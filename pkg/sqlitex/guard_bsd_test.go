//go:build freebsd || netbsd || openbsd || dragonfly

package sqlitex

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// guardFree reports whether a new lock owner could take an exclusive lock on the file at path at this moment. A process closing the
// database must take an exclusive lock on its shared range before it removes the log. guardFree takes and gives back an exclusive flock
// through a new open file description, which the BSDs refuse while this process has a record lock in the file or the guard has its
// flock. Closing that description drops the record locks this process has on the file. The span is the whole file here
func guardFree(path string, _ guardSpan) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	fd := int(f.Fd())
	err = guardFlock(fd, unix.LOCK_EX|unix.LOCK_NB)
	switch {
	case errors.Is(err, unix.EWOULDBLOCK):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, guardFlock(fd, unix.LOCK_UN)
}
