//go:build windows

package proc

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var globalMemoryStatus = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

// What GlobalMemoryStatusEx fills in, laid out as Windows lays out MEMORYSTATUSEX
type memoryStatus struct {
	length          uint32
	load            uint32
	total           uint64
	available       uint64
	pageFile        uint64
	pageFileFree    uint64
	virtual         uint64
	virtualFree     uint64
	extendedVirtual uint64
}

// Memory of this computer as Windows tells it: the physical memory, and what of it is free for new work. false where it can't be read
func ReadMemory() (Memory, bool) {
	if globalMemoryStatus.Find() != nil {
		return Memory{}, false
	}
	status := memoryStatus{}
	status.length = uint32(unsafe.Sizeof(status))
	if done, _, _ := globalMemoryStatus.Call(uintptr(unsafe.Pointer(&status))); done == 0 || status.total == 0 {
		return Memory{}, false
	}
	return Memory{Total: int64(status.total), Available: int64(status.available)}, true
}
