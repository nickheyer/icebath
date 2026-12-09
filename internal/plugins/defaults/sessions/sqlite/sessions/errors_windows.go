//go:build windows

package sessions

import (
	"errors"

	"golang.org/x/sys/windows"
)

// systemFull reports whether err holds the system's own error for a disk with no space left, ERROR_DISK_FULL or ERROR_HANDLE_DISK_FULL,
// or for a user quota that is used up, ERROR_DISK_QUOTA_EXCEEDED, which is a full disk for that user
func systemFull(err error) bool {
	return errors.Is(err, windows.ERROR_DISK_FULL) || errors.Is(err, windows.ERROR_HANDLE_DISK_FULL) ||
		errors.Is(err, windows.ERROR_DISK_QUOTA_EXCEEDED)
}
