//go:build darwin || freebsd

package fsx

import "golang.org/x/sys/unix"

// untoldFolder reports whether dir resides on a non-local filesystem where remote writes may bypass notifications.
func untoldFolder(dir string) bool {
	var st unix.Statfs_t
	return unix.Statfs(dir, &st) != nil || st.Flags&unix.MNT_LOCAL == 0
}

// untoldFile returns false because files always share their parent directory's filesystem on these platforms.
func untoldFile(string) bool {
	return false
}
