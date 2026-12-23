//go:build windows

package logx

import (
	"errors"
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/windows"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// held is false on Windows so log files are closed after each write and do not block rotation.
const held = false

// openAppend opens path for appending with delete/read/write sharing while refusing symlinks.
// Newly created files are restricted to the current user before writing, overriding inherited directory ACLs.
func openAppend(path string) (*os.File, error) {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, &fs.PathError{Op: "open", Path: path, Err: syscall.ELOOP}
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	access := uint32(windows.FILE_APPEND_DATA | windows.FILE_WRITE_ATTRIBUTES | windows.FILE_WRITE_EA | windows.FILE_READ_ATTRIBUTES |
		windows.STANDARD_RIGHTS_WRITE | windows.SYNCHRONIZE)
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	// Separate CREATE_NEW and OPEN_EXISTING calls let us distinguish newly created files from existing ones,
	// retrying if another process creates or removes the file between calls.
	for range 4 {
		handle, err := windows.CreateFile(name, access, share, nil, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if err == nil {
			f := os.NewFile(uintptr(handle), path)
			if err := fsx.Restrict(f, 0o600); err != nil {
				f.Close()
				os.Remove(path)
				return nil, &fs.PathError{Op: "open", Path: path, Err: err}
			}
			return f, nil
		}
		if !errors.Is(err, windows.ERROR_FILE_EXISTS) && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			return nil, &fs.PathError{Op: "open", Path: path, Err: err}
		}
		handle, err = windows.CreateFile(name, access, share, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if err == nil {
			return os.NewFile(uintptr(handle), path), nil
		}
		if !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return nil, &fs.PathError{Op: "open", Path: path, Err: err}
		}
	}
	return nil, &fs.PathError{Op: "open", Path: path, Err: windows.ERROR_FILE_NOT_FOUND}
}

// Open opens a log file for reading with delete/read/write sharing.
func Open(path string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, share, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(handle), path), nil
}

// Adopt is a no-op on Windows.
func Adopt(string) error {
	return nil
}

// Foreign returns false on Windows, where write permissions are governed by ACLs.
func Foreign(string) bool {
	return false
}
