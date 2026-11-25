package fsx

import (
	"os"
	"path/filepath"
	"time"
)

// Removes what the folder holds that was last changed longer ago than the age, files and folders alike; nothing for a folder that is not
// there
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
