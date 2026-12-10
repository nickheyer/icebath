//go:build freebsd || netbsd || openbsd || dragonfly

package sqlitex

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// guardFree reports whether an exclusive flock can be acquired on path (meaning no SQLite record lock or guard flock is active).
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
