//go:build !windows

package install

import (
	"context"
	"os"
)

// replace atomically renames staged over program on Unix; existing processes continue using their open file descriptor.
func replace(staged, program string) (string, error) {
	return "", os.Rename(staged, program)
}

// removable reports whether path can be deleted now. Unix deletes a file that a running process executes like any other file, so every
// backup counts and the removal itself answers to the folder's permissions.
func removable(string) bool {
	return true
}

// keepBackups returns at once on Unix, without a lock: no look at the backups marks a file there, so looks, sweeps and swaps cannot
// disturb each other.
func keepBackups(context.Context, string) (func(), error) {
	return func() {}, nil
}
