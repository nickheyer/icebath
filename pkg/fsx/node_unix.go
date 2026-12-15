//go:build !windows

package fsx

import (
	"io/fs"

	"golang.org/x/sys/unix"
)

// Inspect reads metadata for path via a single lstat without following a trailing symlink.
func Inspect(path string) (Node, error) {
	var st unix.Stat_t
	err := unix.Lstat(path, &st)
	for err == unix.EINTR {
		err = unix.Lstat(path, &st)
	}
	if err != nil {
		return Node{}, &fs.PathError{Op: "lstat", Path: path, Err: err}
	}
	raw := uint32(st.Mode)
	mode := fs.FileMode(raw & 0o777)
	switch raw & unix.S_IFMT {
	case unix.S_IFDIR:
		mode |= fs.ModeDir
	case unix.S_IFLNK:
		mode |= fs.ModeSymlink
	case unix.S_IFREG:
	default:
		mode |= fs.ModeIrregular
	}
	if raw&unix.S_ISUID != 0 {
		mode |= fs.ModeSetuid
	}
	if raw&unix.S_ISGID != 0 {
		mode |= fs.ModeSetgid
	}
	if raw&unix.S_ISVTX != 0 {
		mode |= fs.ModeSticky
	}
	return Node{Mode: mode, Size: st.Size, Written: st.Mtim.Nano(), Changed: st.Ctim.Nano(), Fixed: true, Links: uint64(st.Nlink),
		Device: uint64(st.Dev), Inode: uint64(st.Ino), Flags: fileFlags(&st)}, nil
}
