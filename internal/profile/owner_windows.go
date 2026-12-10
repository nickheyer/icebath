//go:build windows

package profile

import (
	"context"
	"math"

	// Aliased to avoid colliding with the profile package's windows type (windows.go).
	system "golang.org/x/sys/windows"
)

// OwnerOf returns false on Windows because ownership is account-based rather than numeric UID.
func OwnerOf(string) (int, bool) {
	return 0, false
}

// Foreign returns zero on Windows because files do not have numeric UIDs.
func Foreign(context.Context, string, int, int) (int, string) {
	return 0, ""
}

// room returns the available bytes for the current user on the volume containing dir, or -1 if unavailable.
func room(dir string) int64 {
	path, err := system.UTF16PtrFromString(dir)
	if err != nil {
		return -1
	}
	var free, total, all uint64
	if system.GetDiskFreeSpaceEx(path, &free, &total, &all) != nil || total == 0 {
		return -1
	}
	return int64(min(free, math.MaxInt64))
}
