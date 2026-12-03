//go:build darwin || freebsd

package fsx

import "golang.org/x/sys/unix"

// untoldFolder reports whether a change in the folder may come without a notice.
// That is the case on every file system that the system does not mark as local, because another computer may write to it unseen.
func untoldFolder(dir string) bool {
	var st unix.Statfs_t
	return unix.Statfs(dir, &st) != nil || st.Flags&unix.MNT_LOCAL == 0
}

// untoldFile returns false, because these systems never mount a file over a name and a file always sits on its folder's file system.
func untoldFile(string) bool {
	return false
}
