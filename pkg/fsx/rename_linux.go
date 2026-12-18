//go:build linux

package fsx

import (
	"errors"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

// RenameFresh moves src to dst atomically, failing with fs.ErrExist when dst already exists.
// Kernels or filesystems without RENAME_NOREPLACE fall back to the portable no-replace move.
func RenameFresh(src, dst string) error {
	err := unix.Renameat2(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.RENAME_NOREPLACE)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL):
		return renamePortable(src, dst)
	case errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOTEMPTY):
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: fs.ErrExist}
	}
	return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
}
