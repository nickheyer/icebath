//go:build linux

package server

import (
	"errors"

	"golang.org/x/sys/unix"
)

// accessList reports whether the file at path carries a POSIX access list beyond its mode bits, or whether that cannot be told. A file
// system without extended attributes cannot carry one.
func accessList(path string) bool {
	_, err := unix.Lgetxattr(path, "system.posix_acl_access", nil)
	switch {
	case err == nil:
		return true
	case errors.Is(err, unix.ENODATA), errors.Is(err, unix.ENOTSUP), errors.Is(err, unix.EOPNOTSUPP):
		return false
	}
	return true
}
