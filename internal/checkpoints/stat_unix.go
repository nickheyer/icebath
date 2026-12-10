//go:build !windows

package checkpoints

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// identity returns the device ID and inode for path, following symlinks.
func identity(path string) (uint64, uint64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, 0, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, errors.New("filesystem did not report a device number for the file")
	}
	return uint64(stat.Dev), uint64(stat.Ino), nil
}

// missing reports whether err indicates a missing path rather than another stat error.
func missing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.EBADF) || errors.Is(err, syscall.ELOOP)
}

// mount reports whether path is a mount point (differs in device from parent or shares parent's inode).
func mount(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	parent, err := os.Lstat(filepath.Join(path, ".."))
	if err != nil {
		return false
	}
	a, ok := info.Sys().(*syscall.Stat_t)
	b, ok2 := parent.Sys().(*syscall.Stat_t)
	return ok && ok2 && (a.Dev != b.Dev || a.Ino == b.Ino)
}
