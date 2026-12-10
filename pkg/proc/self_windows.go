//go:build windows

package proc

import (
	"errors"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	selfKernel         = windows.NewLazySystemDLL("kernel32.dll")
	processMemoryInfo  = selfKernel.NewProc("K32GetProcessMemoryInfo")
	queryWorkingSet    = selfKernel.NewProc("K32QueryWorkingSet")
	processHandleCount = selfKernel.NewProc("GetProcessHandleCount")
)

// memoryCounters mirrors Windows PROCESS_MEMORY_COUNTERS_EX2 (older builds populate only through privateUsage).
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
	privateUsage               uintptr
	privateWorkingSet          uintptr
	sharedCommitUsage          uint64
}

// ReadSelf queries Windows working set, private memory, handle count, and process CPU times.
func ReadSelf() Self {
	s := unknown()
	self := windows.CurrentProcess()
	if processMemoryInfo.Find() == nil {
		counters := memoryCounters{}
		full := uint32(unsafe.Sizeof(counters))
		counters.size = full
		read := memoryInfo(self, &counters)
		if !read {
			// Fall back to smaller PROCESS_MEMORY_COUNTERS size on older Windows builds.
			counters.size = uint32(unsafe.Offsetof(counters.privateUsage))
			read = memoryInfo(self, &counters)
		}
		if read {
			s.Resident, s.Peak = int64(counters.workingSet), int64(counters.peakWorkingSet)
			// A zero privateWorkingSet indicates the OS did not populate the EX2 field; fall back to QueryWorkingSet.
			if counters.size == full && counters.privateWorkingSet > 0 {
				s.Anonymous = int64(counters.privateWorkingSet)
			} else {
				s.Anonymous = privateWorking(self)
			}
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

// memoryInfo invokes K32GetProcessMemoryInfo for the struct size set in counters.size.
func memoryInfo(self windows.Handle, counters *memoryCounters) bool {
	done, _, _ := processMemoryInfo.Call(uintptr(self), uintptr(unsafe.Pointer(counters)), uintptr(counters.size))
	return done != 0
}

// privateWorking counts non-shared working set pages via K32QueryWorkingSet (shared bit at bit 8), returning -1 on failure.
func privateWorking(self windows.Handle) int64 {
	if queryWorkingSet.Find() != nil {
		return -1
	}
	pages := 4096
	for range 4 {
		list := make([]uintptr, pages+1)
		done, _, err := queryWorkingSet.Call(uintptr(self), uintptr(unsafe.Pointer(&list[0])), uintptr(len(list))*unsafe.Sizeof(list[0]))
		if done != 0 {
			private := 0
			for _, page := range list[1 : 1+min(int(list[0]), pages)] {
				if page&(1<<8) == 0 {
					private++
				}
			}
			return int64(private) * int64(os.Getpagesize())
		}
		if !errors.Is(err, windows.ERROR_BAD_LENGTH) {
			return -1
		}
		// list[0] contains the required page count; pad by 12.5% + 256 pages for growth before retry.
		pages = int(list[0]) + int(list[0])/8 + 256
	}
	return -1
}

// ticks converts a Windows Filetime to 100-nanosecond units.
func ticks(t windows.Filetime) float64 {
	return float64(uint64(t.HighDateTime)<<32 | uint64(t.LowDateTime))
}
