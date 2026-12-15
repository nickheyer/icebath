//go:build windows

package sqlitex

import (
	"os"

	"golang.org/x/sys/windows"
)

// HeldOpen reports false on Windows because byte-range locks belong to the handle that acquired them rather than the process.
func HeldOpen(string) bool { return false }

// ReleaseRegular is a no-op on Windows because OpenRegular does not park file handles.
func ReleaseRegular(string) int { return 0 }

// isSafeOpenFD always returns false on Windows because OpenRegular does not park file handles.
func isSafeOpenFD(int) bool { return false }

// OpenRegular opens a regular disk file for reading with FILE_SHARE_DELETE, rejecting directories, named pipes, and device handles.
func OpenRegular(path string) (*RegularFile, os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, info, ErrNotRegular
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	if kind, err := windows.GetFileType(h); err != nil || kind != windows.FILE_TYPE_DISK {
		_ = windows.CloseHandle(h)
		return nil, info, ErrNotRegular
	}
	f := os.NewFile(uintptr(h), path)
	opened, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !opened.Mode().IsRegular() {
		_ = f.Close()
		return nil, opened, ErrNotRegular
	}
	return &RegularFile{file: f, info: opened, name: path, done: f.Close}, opened, nil
}
