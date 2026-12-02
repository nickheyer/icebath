//go:build windows

package proc

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	selfKernel         = windows.NewLazySystemDLL("kernel32.dll")
	processMemoryInfo  = selfKernel.NewProc("K32GetProcessMemoryInfo")
	processHandleCount = selfKernel.NewProc("GetProcessHandleCount")
)

// What K32GetProcessMemoryInfo fills in, laid out as Windows lays out PROCESS_MEMORY_COUNTERS
type memoryCounters struct {
	size                       uint32
	pageFaults                 uint32
	peakWorkingSet             uintptr
	workingSet                 uintptr
	quotaPeakPagedPoolUsage    uintptr
	quotaPagedPoolUsage        uintptr
	quotaPeakNonPagedPoolUsage uintptr
	quotaNonPagedPoolUsage     uintptr
	pagefileUsage              uintptr
	peakPagefileUsage          uintptr
}

// What Windows says of this process: its working set now and at most, the memory it commits that no file backs, the handles it holds open,
// and its processor time
func ReadSelf() Self {
	s := unknown()
	self := windows.CurrentProcess()
	if processMemoryInfo.Find() == nil {
		counters := memoryCounters{}
		counters.size = uint32(unsafe.Sizeof(counters))
		if done, _, _ := processMemoryInfo.Call(uintptr(self), uintptr(unsafe.Pointer(&counters)), uintptr(counters.size)); done != 0 {
			s.Resident, s.Peak, s.Anonymous = int64(counters.workingSet), int64(counters.peakWorkingSet), int64(counters.pagefileUsage)
		}
	}
	if processHandleCount.Find() == nil {
		var count uint32
		if done, _, _ := processHandleCount.Call(uintptr(self), uintptr(unsafe.Pointer(&count))); done != 0 {
			s.Files = int64(count)
		}
	}
	var created, exited, kernel, user windows.Filetime
	if windows.GetProcessTimes(self, &created, &exited, &kernel, &user) == nil {
		s.User, s.System = ticks(user)/1e7, ticks(kernel)/1e7
	}
	return s
}

// The hundreds of nanoseconds a span of time Windows gives counts
func ticks(t windows.Filetime) float64 {
	return float64(uint64(t.HighDateTime)<<32 | uint64(t.LowDateTime))
}
