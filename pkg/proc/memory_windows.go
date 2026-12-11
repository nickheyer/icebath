//go:build windows

package proc

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var globalMemoryStatus = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

// memoryStatus mirrors the Windows MEMORYSTATUSEX struct.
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

// ReadMemory queries Windows GlobalMemoryStatusEx for total and available physical memory and the page file in use.
func ReadMemory() (Memory, bool) {
	if globalMemoryStatus.Find() != nil {
		return Memory{}, false
	}
	status := memoryStatus{}
	status.length = uint32(unsafe.Sizeof(status))
	if done, _, _ := globalMemoryStatus.Call(uintptr(unsafe.Pointer(&status))); done == 0 || status.total == 0 {
		return Memory{}, false
	}
	// The commit charge counts physical memory and the page file together, so the physical part is taken out.
	committed := int64(status.pageFile - status.pageFileFree)
	physical := int64(status.total - status.available)
	return Memory{Total: int64(status.total), Available: int64(status.available), Swap: max(committed-physical, 0)}, true
}
