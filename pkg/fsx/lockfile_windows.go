//go:build windows

package fsx

import (
	"errors"
	"io/fs"
	"os"

	"golang.org/x/sys/windows"
)

// lockMode is the permission of a new lock file. Windows applies only the read-only attribute from it and tightens its DACL via tighten.
const lockMode = 0o600

// openLockFile opens or creates a lock file on Windows with FILE_SHARE_DELETE and FILE_FLAG_OPEN_REPARSE_POINT so stale lock files can be
// renamed away while held open and symlinks or junctions at path are never traversed.
func openLockFile(path string, flags int, perm os.FileMode) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	var access uint32
	switch flags & (os.O_RDONLY | os.O_WRONLY | os.O_RDWR) {
	case os.O_WRONLY:
		access = windows.GENERIC_WRITE
	case os.O_RDWR:
		access = windows.GENERIC_READ | windows.GENERIC_WRITE
	default:
		access = windows.GENERIC_READ
	}
	var mode uint32
	switch {
	case flags&(os.O_CREATE|os.O_EXCL) == os.O_CREATE|os.O_EXCL:
		mode = windows.CREATE_NEW
	case flags&(os.O_CREATE|os.O_TRUNC) == os.O_CREATE|os.O_TRUNC:
		mode = windows.CREATE_ALWAYS
	case flags&os.O_CREATE != 0:
		mode = windows.OPEN_ALWAYS
	case flags&os.O_TRUNC != 0:
		mode = windows.TRUNCATE_EXISTING
	default:
		mode = windows.OPEN_EXISTING
	}
	attrs := uint32(windows.FILE_FLAG_OPEN_REPARSE_POINT | windows.FILE_ATTRIBUTE_NORMAL)
	if perm != 0 && perm&0o200 == 0 {
		attrs = windows.FILE_FLAG_OPEN_REPARSE_POINT | windows.FILE_ATTRIBUTE_READONLY
	}
	h, err := windows.CreateFile(name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, mode, attrs, 0)
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) && reparseTag(path) != 0 {
			return nil, &UnsafeLockError{Path: path}
		}
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(h), path)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		f.Close()
		return nil, &fs.PathError{Op: "stat", Path: path, Err: err}
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_DEVICE) != 0 {
		f.Close()
		return nil, &UnsafeLockError{Path: path}
	}
	return f, nil
}

// tighten refuses a lock file f opened at path that is not a singly linked regular file, and restricts its DACL before writing into it.
func tighten(f *os.File, path string) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return err
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_DEVICE) != 0 {
		return &UnsafeLockError{Path: path}
	}
	if info.NumberOfLinks > 1 {
		return &UnsafeLockError{Path: path, Linked: true}
	}
	return tightenLockACL(f, path)
}

// planted reports whether err already signals an unsafe planted lock entry.
func planted(err error) bool {
	var unsafe *UnsafeLockError
	return errors.As(err, &unsafe)
}

// replaceStale never removes a lock file on Windows: an open that fails there is a sharing violation, which means a live holder.
func replaceStale(_ string, cause error) (bool, error) { return false, cause }

// sameFile reports whether path (without traversing reparse points) still resolves to the same underlying file as f.
func sameFile(f *os.File, path string) bool {
	var held, current windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &held) != nil {
		return false
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	h, err := windows.CreateFile(p, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	if windows.GetFileInformationByHandle(h, &current) != nil {
		return false
	}
	if current.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false
	}
	return held.VolumeSerialNumber == current.VolumeSerialNumber &&
		held.FileIndexHigh == current.FileIndexHigh &&
		held.FileIndexLow == current.FileIndexLow
}

// stillNames reports whether path still names the file f locked after any stale-lock rename via discard.
func stillNames(f *os.File, path string) bool { return sameFile(f, path) }
