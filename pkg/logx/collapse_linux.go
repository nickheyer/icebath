//go:build linux

package logx

import (
	"os"

	"golang.org/x/sys/unix"
)

// collapse removes whole leading filesystem blocks from f (after the first copied bytes have been copied out)
// and returns the byte count removed, always strictly less than copied. Because FALLOC_FL_COLLAPSE_RANGE shifts
// trailing bytes atomically, concurrent appends survive at the new end rather than being lost to truncation.
// Returns 0 unchanged if the filesystem does not support collapsing or copied is at most one block.
func collapse(f *os.File, copied int64) int64 {
	conn, err := f.SyscallConn()
	if err != nil {
		return 0
	}
	var cut int64
	conn.Control(func(fd uintptr) {
		var volume unix.Statfs_t
		if err := unix.Fstatfs(int(fd), &volume); err != nil || volume.Bsize <= 0 {
			return
		}
		block := int64(volume.Bsize)
		whole := (copied - 1) / block * block
		if whole <= 0 {
			return
		}
		for {
			err := unix.Fallocate(int(fd), unix.FALLOC_FL_COLLAPSE_RANGE, 0, whole)
			if err == unix.EINTR {
				continue
			}
			if err == nil {
				cut = whole
			}
			return
		}
	})
	return cut
}
