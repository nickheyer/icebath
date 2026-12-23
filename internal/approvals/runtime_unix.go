//go:build !windows

package approvals

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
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

// openRegular opens a regular file without blocking on FIFOs or device nodes and without dropping process-wide POSIX fcntl SQLite locks.
func openRegular(path string) (*sqlitex.RegularFile, os.FileInfo, error) {
	f, info, err := sqlitex.OpenRegular(path)
	if errors.Is(err, sqlitex.ErrNotRegular) {
		return nil, nil, errKind
	}
	return f, info, err
}

// openFolder opens a directory without blocking on FIFOs or device nodes.
func openFolder(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	return f, nil
}
