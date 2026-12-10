//go:build !windows

package config

import (
	"os"
	"path/filepath"
	"syscall"
)

// foreign reports whether path or its nearest existing parent directory is owned by another UID than the current process.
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
