//go:build !windows

package sessions

import (
	"io/fs"
	"syscall"
)

// Flags a new database file is made with, refusing a link planted in its place
const createFlags = syscall.O_NOFOLLOW | syscall.O_CLOEXEC

// Why this user may not read and write the path, nil when it may
func access(path string) error {
	return syscall.Access(path, 0x2|0x4)
}

// Device and inode of the file, which tell one file from another put in its place
func identity(_ string, info fs.FileInfo) (uint64, uint64) {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(stat.Dev), uint64(stat.Ino)
	}
	return 0, 0
}
