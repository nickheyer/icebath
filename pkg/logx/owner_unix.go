//go:build !windows

package logx

import (
	"os"
	"path/filepath"
	"syscall"
)

// A log file is held open between records, its identity looked at before each, since moving it under a writer takes nothing from it
const held = true

// Opens the file at the path to append to, made owner-only when missing, refusing a link put in its place, which would have the log
// written to a file it names
func openAppend(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
}

// Opens the log file at the path to read, the processes that write it turning it over meanwhile as they would
func Open(path string) (*os.File, error) {
	return os.Open(path)
}

// Gives the file or folder at the path the owner of the folder it is in, when this process runs as root and that folder is another user's,
// so the user icebath runs as can write it later, as when icebath ran under sudo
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

// Whether the file or folder at the path belongs to a user other than the one this process runs as, who then may not write it
func Foreign(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(owner.Uid) != os.Geteuid()
}
