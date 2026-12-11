//go:build !windows

package server

import (
	"errors"
	"math"
	"os"
	"syscall"
)

// unwritable reports whether err is a write failure that leaves the store unwritable until a person fixes the disk: a read-only mount,
// missing permission, a full disk or an exhausted quota.
func unwritable(err error) bool {
	for _, code := range []syscall.Errno{syscall.EROFS, syscall.EACCES, syscall.EPERM, syscall.ENOSPC, syscall.EDQUOT} {
		if errors.Is(err, code) {
			return true
		}
	}
	return false
}

// freeBytes returns the bytes this process can still write on the filesystem holding dir, or -1 when unknown. Root may also fill the
// blocks reserved for it, so a disk that is full for other users is not full for root.
func freeBytes(dir string) int64 {
	var stat syscall.Statfs_t
	if syscall.Statfs(dir, &stat) != nil || stat.Blocks == 0 {
		return -1
	}
	blocks := uint64(stat.Bavail)
	if os.Geteuid() == 0 {
		blocks = uint64(stat.Bfree)
	}
	return int64(min(blocks*uint64(stat.Bsize), math.MaxInt64))
}
