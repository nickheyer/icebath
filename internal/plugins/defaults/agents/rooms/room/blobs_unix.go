//go:build !windows

package room

import (
	"os"

	"golang.org/x/sys/unix"
)

// Opens the bytes of a blob to read, refusing a link put in place of their file
func openBlob(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
}

// Flushes the entries of a folder, so a file moved into it outlives a crash
func syncFolder(dir string) {
	if folder, err := os.Open(dir); err == nil {
		_ = folder.Sync()
		folder.Close()
	}
}
