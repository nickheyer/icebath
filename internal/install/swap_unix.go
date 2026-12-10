//go:build !windows

package install

import "os"

// replace atomically renames staged over program on Unix; existing processes continue using their open file descriptor.
func replace(staged, program string) (string, error) {
	return "", os.Rename(staged, program)
}
