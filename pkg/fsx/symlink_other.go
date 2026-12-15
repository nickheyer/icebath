//go:build !windows

package fsx

import (
	"errors"
	"io/fs"
)

// LinkRefused reports whether an os.Symlink error indicates that the filesystem or account cannot
// create symlinks at all, rather than a per-path error.
func LinkRefused(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, errors.ErrUnsupported)
}
