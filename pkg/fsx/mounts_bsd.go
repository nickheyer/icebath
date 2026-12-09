//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package fsx

import (
	"errors"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// mountKind asks the system for the kind of file system of the folder, in lower case, or of the nearest folder above it while the path is
// not there yet, which is the file system a folder made there is on. Empty when the system can't answer for the path
func mountKind(folder string) string {
	for {
		kind, err := fsKind(folder)
		if err == nil {
			return strings.ToLower(kind)
		}
		parent := filepath.Dir(folder)
		if parent == folder || !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.ENOTDIR) {
			return ""
		}
		folder = parent
	}
}
