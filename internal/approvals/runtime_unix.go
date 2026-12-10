//go:build !windows

package approvals

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// enterable reports whether path resolves to an existing directory searchable by this process.
func enterable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir() && unix.Access(path, unix.X_OK) == nil
}

// processGroup returns the process group ID for negative-PID kill calls.
func processGroup() int {
	return unix.Getpgrp()
}

// processSession returns the session ID, or 0 if unavailable.
func processSession() int {
	sid, err := unix.Getsid(0)
	if err != nil {
		return 0
	}
	return sid
}

// errKind indicates a path is neither a regular file nor a directory.
var errKind = errors.New("not a regular file or folder")

// openRegular opens a regular file without blocking on FIFOs or device nodes, rechecking file type after open.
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

// openFolder opens a directory without blocking on FIFOs or device nodes.
func openFolder(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	return f, nil
}
