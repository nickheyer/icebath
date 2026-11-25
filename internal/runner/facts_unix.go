//go:build !windows

package runner

import (
	"errors"
	"time"

	"golang.org/x/sys/unix"
)

// A file as the system knows it: its device and inode
type identity struct {
	dev, ino uint64
}

func (i identity) same(other identity) bool {
	return i == other
}

// Facts of the regular file at the path, through links, its time of change among them; false for a path that is no regular file or can't
// be looked at
func factsOf(path string) (facts, bool) {
	var st unix.Stat_t
	err := unix.Stat(path, &st)
	for errors.Is(err, unix.EINTR) {
		err = unix.Stat(path, &st)
	}
	if err != nil || uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG {
		return facts{}, false
	}
	return facts{id: identity{dev: uint64(st.Dev), ino: uint64(st.Ino)}, size: st.Size, modified: time.Unix(0, st.Mtim.Nano()),
		changed: time.Unix(0, st.Ctim.Nano())}, true
}
