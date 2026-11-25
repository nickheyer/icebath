//go:build windows

package engine

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var memoryStatus = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

// MEMORYSTATUSEX as Windows lays it out
type memoryStatusEx struct {
	length, load                       uint32
	total, available, pageFile, commit uint64
	virtual, virtualFree, extended     uint64
}

// Bytes Windows lets a program commit now, less the margin left to the system: on shared memory, what the server may still take; false
// where Windows does not say
func commitRoom() (int64, bool) {
	if memoryStatus.Find() != nil {
		return 0, false
	}
	status := memoryStatusEx{}
	status.length = uint32(unsafe.Sizeof(status))
	if done, _, _ := memoryStatus.Call(uintptr(unsafe.Pointer(&status))); done == 0 || status.pageFile == 0 {
		return 0, false
	}
	margin := max(marginFloor, int64(float64(status.total)*marginShare))
	return max(0, int64(status.commit)-margin), true
}
