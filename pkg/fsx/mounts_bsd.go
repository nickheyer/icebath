//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package fsx

import (
	"errors"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// mountKind queries the lowercase filesystem type of folder or its nearest existing ancestor directory, returning empty on error.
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
