//go:build !windows

package config

import (
	"os"
	"path/filepath"
	"syscall"
)

// Whether the folder at the path, or the nearest folder above it that exists, belongs to another account than the one icebath runs as,
// which may then refuse what this one writes there. A link is followed, as a write through it is
func foreign(path string) bool {
	for {
		info, err := os.Stat(path)
		if err == nil {
			owner, ok := info.Sys().(*syscall.Stat_t)
			return ok && int(owner.Uid) != os.Geteuid()
		}
		up := filepath.Dir(path)
		if up == path {
			return false
		}
		path = up
	}
}
