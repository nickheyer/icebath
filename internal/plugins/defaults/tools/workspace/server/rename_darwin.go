package server

import (
	"errors"

	"golang.org/x/sys/unix"
)

// renameFresh moves path to destination atomically, failing when destination exists. File systems without RENAME_EXCL fall back to
// the portable no-replace move.
func renameFresh(path, destination string) error {
	err := unix.RenamexNp(path, destination, unix.RENAME_EXCL)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EINVAL):
		return renamePortable(path, destination)
	case errors.Is(err, unix.EEXIST):
		return failure(codeTaken, "")
	}
	return hostCode(err)
}
