//go:build windows

package server

import (
	"errors"
	"io/fs"
	"math"
	"syscall"

	"golang.org/x/sys/windows"
)

// unwritable reports whether err is a write failure that leaves the store unwritable until a person fixes the disk: a write-protected
// volume, missing permission, a full disk or an exhausted quota.
func unwritable(err error) bool {
	if errors.Is(err, fs.ErrPermission) {
		return true
	}
	for _, code := range []syscall.Errno{windows.ERROR_ACCESS_DENIED, windows.ERROR_WRITE_PROTECT, windows.ERROR_HANDLE_DISK_FULL,
		windows.ERROR_DISK_FULL, windows.ERROR_DISK_QUOTA_EXCEEDED} {
		if errors.Is(err, code) {
			return true
		}
	}
	return false
}

// freeBytes returns the bytes the current user can still write on the volume holding dir, or -1 when unknown.
func freeBytes(dir string) int64 {
	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return -1
	}
	var free, total, all uint64
	if windows.GetDiskFreeSpaceEx(path, &free, &total, &all) != nil || total == 0 {
		return -1
	}
	return int64(min(free, math.MaxInt64))
}
