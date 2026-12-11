//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package server

import (
	"os"
	"strconv"
	"syscall"
)

// identity returns the file's inode and change time for a change stamp, so a file replaced by another of the same size and
// modification time still reads as changed.
func identity(info os.FileInfo) string {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return " " + strconv.FormatUint(uint64(stat.Ino), 10) + " " + strconv.FormatInt(changed(stat), 10)
	}
	return ""
}
