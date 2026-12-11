package fsx

import (
	"math"

	"golang.org/x/sys/unix"
)

// Disk returns available user bytes and total volume size for path, or false if unavailable. NetBSD reports volume sizes through
// statvfs, counted in fragments.
func Disk(path string) (free, total int64, ok bool) {
	var stat unix.Statvfs_t
	if unix.Statvfs(path, &stat) != nil || stat.Blocks == 0 {
		return 0, 0, false
	}
	unit := max(uint64(stat.Frsize), 1)
	free = int64(min(uint64(stat.Bavail)*unit, math.MaxInt64))
	total = int64(min(uint64(stat.Blocks)*unit, math.MaxInt64))
	return free, total, true
}
