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

// tighten validates lock file f before writing to it, rejecting non-regular or multi-linked files
// because stamping truncates the file. It then enforces private or group-shared ACLs via
// settleLockACL, matching the permission contract on Unix.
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
	if err := settleLockACL(f, path); err != nil {
		var unsafe *UnsafeFileError
		if errors.As(err, &unsafe) {
			return &UnsafeLockError{Path: path}
		}
		return err
	}
	return nil
}

// planted reports whether err already signals an unsafe planted lock entry.
func planted(err error) bool {
	var unsafe *UnsafeLockError
	return errors.As(err, &unsafe)
}

// replaceStale removes an inaccessible lock file at path after proving no process holds it: it
// opens the file read-only, checks that any recorded holder is dead, acquires a read-only lock,
// and moves the file aside while holding that lock so late lockers cannot share locks across old
// and new files (callers verify stillNames). Returns true when path can be retried, or a
// ForeignLockError if the file is actively held, unreadable, or cannot be removed.
func replaceStale(path string, cause error) (bool, error) {
	if !errors.Is(cause, windows.ERROR_ACCESS_DENIED) || reparseTag(path) != 0 {
		return false, cause
	}
	probe, err := openLockFile(path, os.O_RDONLY, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return true, nil
	case planted(err):
		return false, err
	case errors.Is(err, fs.ErrPermission):
		return false, &ForeignLockError{Path: path}
	case err != nil:
		return false, cause
	}
	defer probe.Close()
	if r, _ := recorded(probe); alive(r) {
		return false, &ForeignLockError{Path: path, Held: true}
	}
	free, err := tryLock(probe)
	switch {
	case err != nil:
		// Cannot verify the file is free on a volume that does not support file locks.
		return false, &ForeignLockError{Path: path}
	case !free:
		if !sameFile(probe, path) {
			// Another same-account process already replaced the stale file, so retry opening it.
			return true, nil
		}
		return false, &ForeignLockError{Path: path, Held: true}
	}
	defer unlock(probe)
	if !sameFile(probe, path) {
		return true, nil
	}
	if err := discard(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, &ForeignLockError{Path: path}
	}
	return true, nil
}

// sameHandleInfo reports whether two file information records identify the same file on the same volume.
func sameHandleInfo(a, b windows.ByHandleFileInformation) bool {
	return a.VolumeSerialNumber == b.VolumeSerialNumber &&
		a.FileIndexHigh == b.FileIndexHigh &&
		a.FileIndexLow == b.FileIndexLow
}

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
	return sameHandleInfo(held, current)
}

// stillNames reports whether path still names the file f locked after any stale-lock rename via discard.
func stillNames(f *os.File, path string) bool { return sameFile(f, path) }
