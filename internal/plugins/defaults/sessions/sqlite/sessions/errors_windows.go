//go:build windows

package sessions

import (
	"errors"

	"golang.org/x/sys/windows"
)

// systemFull reports whether err is a disk-space exhaustion error (ERROR_DISK_FULL, ERROR_HANDLE_DISK_FULL) or quota error (ERROR_DISK_QUOTA_EXCEEDED).
func systemFull(err error) bool {
	return errors.Is(err, windows.ERROR_DISK_FULL) || errors.Is(err, windows.ERROR_HANDLE_DISK_FULL) ||
		errors.Is(err, windows.ERROR_DISK_QUOTA_EXCEEDED)
}
