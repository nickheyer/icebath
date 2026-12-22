//go:build linux

package logx

import (
	"os"

	"golang.org/x/sys/unix"
)

// collapse removes the whole file system blocks within the first limit bytes of f and returns how many bytes it removed.
// FALLOC_FL_COLLAPSE_RANGE does it in one step under the lock the kernel takes for every write, so the bytes a writer appends meanwhile
// move down with the rest and every one of them stays. limit has to be less than the size of f. It returns 0 and changes nothing when
// the file system cannot collapse a range or limit is less than one block.
func collapse(f *os.File, limit int64) int64 {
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
		whole := limit / block * block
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
