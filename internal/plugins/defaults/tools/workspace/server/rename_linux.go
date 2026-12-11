package server

import (
	"errors"

	"golang.org/x/sys/unix"
)

// renameFresh moves path to destination atomically, failing when destination exists. Kernels or file systems without
// RENAME_NOREPLACE fall back to the portable no-replace move.
func renameFresh(path, destination string) error {
	err := unix.Renameat2(unix.AT_FDCWD, path, unix.AT_FDCWD, destination, unix.RENAME_NOREPLACE)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL):
		return renamePortable(path, destination)
	case errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOTEMPTY):
		return failure(codeTaken, "")
	}
	return hostCode(err)
}
