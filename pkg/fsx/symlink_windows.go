//go:build windows

package fsx

import (
	"errors"
	"io/fs"

	"golang.org/x/sys/windows"
)

// LinkRefused reports whether an os.Symlink error indicates that the account lacks symlink
// privileges (administrator or Developer Mode) or the volume does not support symlinks, rather
// than a per-path error.
func LinkRefused(err error) bool {
	return errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) || errors.Is(err, windows.ERROR_INVALID_FUNCTION) ||
		errors.Is(err, fs.ErrPermission) || errors.Is(err, errors.ErrUnsupported)
}
