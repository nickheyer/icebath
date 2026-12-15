//go:build !windows && !netbsd && !openbsd && !solaris

package fsx

import (
	"math"

	"golang.org/x/sys/unix"
)

// Disk returns available user bytes and total volume size for path, or false if unavailable.
func Disk(path string) (free, total int64, ok bool) {
	var stat unix.Statfs_t
	if unix.Statfs(path, &stat) != nil || stat.Blocks == 0 {
		return 0, 0, false
	}
	free = int64(min(uint64(stat.Bavail)*uint64(stat.Bsize), math.MaxInt64))
	total = int64(min(uint64(stat.Blocks)*uint64(stat.Bsize), math.MaxInt64))
	return free, total, true
}
