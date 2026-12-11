//go:build !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package server

import "os"

// identity adds nothing where the file system reports no inode, so a change stamp is the size and modification time.
func identity(os.FileInfo) string { return "" }
