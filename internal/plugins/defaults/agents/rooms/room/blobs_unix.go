//go:build !windows

package room

import (
	"os"

	"golang.org/x/sys/unix"
)

// openBlob opens a blob file without following symlinks.
func openBlob(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
}

// syncFolder fsyncs dir so renamed blob files persist across crashes.
func syncFolder(dir string) {
	if folder, err := os.Open(dir); err == nil {
		_ = folder.Sync()
		folder.Close()
	}
}
