//go:build !windows

package approvals

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// Whether a cd can enter the path: a folder, through links, that this process may search
func enterable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir() && unix.Access(path, unix.X_OK) == nil
}

// Process group of this process, which a kill of its negative id reaches
func processGroup() int {
	return unix.Getpgrp()
}

// Session of this process, 0 when it can't be read
func processSession() int {
	sid, err := unix.Getsid(0)
	if err != nil {
		return 0
	}
	return sid
}

// A path the floor reads is not a regular file, or not a folder
var errKind = errors.New("not a regular file or folder")

// Opens a regular file to read: a path that is no regular file through its links is never opened, and one swapped for a FIFO or a device
// after the look is neither waited on nor kept, as it opens without blocking and is looked at again once open
func openRegular(path string) (*os.File, os.FileInfo, error) {
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return nil, nil, errKind
	}
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, nil, errKind
	}
	return f, info, nil
}

// Opens a folder to list, never waiting on a FIFO or a device in its place
func openFolder(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	return f, nil
}
