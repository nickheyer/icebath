//go:build windows

package profile

import (
	"context"
	"math"

	// Named for the system, as the package has windows of its own: those of the app open on a profile (windows.go)
	system "golang.org/x/sys/windows"
)

// Windows files have no user id to compare, so ownership is never refused
func OwnerOf(string) (int, bool) {
	return 0, false
}

// Entries of another user, which Windows files have no user id to tell: none
func Foreign(context.Context, string, int, int) (int, string) {
	return 0, ""
}

// Bytes a user may still store on the volume of the folder, negative when the volume tells nothing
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
