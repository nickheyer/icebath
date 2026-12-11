package fsx

import (
	"math"

	"golang.org/x/sys/unix"
)

// Disk returns available user bytes and total volume size for path, or false if unavailable. OpenBSD names its statfs fields with
// an F_ prefix and may report negative available space to unprivileged users, which counts as none.
func Disk(path string) (free, total int64, ok bool) {
	var stat unix.Statfs_t
	if unix.Statfs(path, &stat) != nil || stat.F_blocks == 0 {
		return 0, 0, false
	}
	unit := uint64(stat.F_bsize)
	free = int64(min(uint64(max(stat.F_bavail, 0))*unit, math.MaxInt64))
	total = int64(min(uint64(stat.F_blocks)*unit, math.MaxInt64))
	return free, total, true
}
