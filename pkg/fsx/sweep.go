package fsx

import (
	"os"
	"path/filepath"
	"time"
)

// Sweep removes entries in dir older than age, ignoring a missing directory.
func Sweep(dir string, age time.Duration) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-age)
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) {
			os.RemoveAll(filepath.Join(dir, entry.Name()))
		}
	}
}
