//go:build !windows

package fsx

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// flushFile flushes the file or folder at path with the same call Write flushes a file with, which on macOS asks the drive to empty its
// cache too. A link needs nothing, since its folder's flush keeps its entry.
func flushFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	err = f.Sync()
	if closed := f.Close(); err == nil {
		err = closed
	}
	return err
}

// flushFolder flushes the entries of the folder at path, as Write does after its rename. A filesystem that refuses to flush a folder
// with EINVAL or ENOTSUP keeps entries its own way, and Write passes over that refusal the same way.
func flushFolder(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Sync(); err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOTSUP) {
		return err
	}
	return nil
}
