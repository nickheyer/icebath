//go:build netbsd

package fsx

import "golang.org/x/sys/unix"

// fsKind returns the OS filesystem type name for path.
func fsKind(path string) (string, error) {
	var st unix.Statvfs_t
	if err := unix.Statvfs(path, &st); err != nil {
		return "", err
	}
	return unix.ByteSliceToString(st.Fstypename[:]), nil
}
