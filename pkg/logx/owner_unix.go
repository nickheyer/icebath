//go:build !windows

package logx

import (
	"os"
	"path/filepath"
	"syscall"
)

// held indicates log files stay open between writes on Unix.
const held = true

// openAppend opens path for appending with 0600 permissions, refusing symlinks.
func openAppend(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
}

// Open opens a log file for reading.
func Open(path string) (*os.File, error) {
	return os.Open(path)
}

// Adopt sets ownership of path to match its parent directory when running as root (for example under sudo).
func Adopt(path string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	info, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return err
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid == 0 {
		return nil
	}
	return os.Lchown(path, int(owner.Uid), int(owner.Gid))
}

// Foreign reports whether path is owned by a different user than the current effective UID.
func Foreign(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(owner.Uid) != os.Geteuid()
}
