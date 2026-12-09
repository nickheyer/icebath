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

// memoryCounters is the PROCESS_MEMORY_COUNTERS_EX2 record that K32GetProcessMemoryInfo fills, laid out the way Windows lays it out.
// Windows builds before 20348 fill only the fields up to privateUsage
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

// ReadSelf reads the figures Windows reports about this process. The working set gives the memory resident now and at its peak, and its
// private part gives the anonymous memory. Windows also counts the handles open and the processor time
func ReadSelf() Self {
	s := unknown()
	self := windows.CurrentProcess()
	if processMemoryInfo.Find() == nil {
		counters := memoryCounters{}
		full := uint32(unsafe.Sizeof(counters))
		counters.size = full
		read := memoryInfo(self, &counters)
		if !read {
			// A Windows build that refuses the larger record is asked for PROCESS_MEMORY_COUNTERS, which ends where privateUsage starts
			counters.size = uint32(unsafe.Offsetof(counters.privateUsage))
			read = memoryInfo(self, &counters)
		}
		if read {
			s.Resident, s.Peak = int64(counters.workingSet), int64(counters.peakWorkingSet)
			// A running process always has private pages resident, so a zero private working set means this build left the field unfilled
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

// memoryInfo asks K32GetProcessMemoryInfo to fill counters up to the size they carry, and reports whether it did
func memoryInfo(self windows.Handle, counters *memoryCounters) bool {
	done, _, _ := processMemoryInfo.Call(uintptr(self), uintptr(unsafe.Pointer(counters)), uintptr(counters.size))
	return done != 0
}

// privateWorking returns the bytes in the working set that no other process shares, counted from the list K32QueryWorkingSet gives for
// every page in it, or -1 when the list can't be read. The list starts with the number of pages, then one word for each page with the
// shared flag in bit 8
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
		// The first word gives the number of pages in the working set now, and the extra room covers pages added before the next call
		pages = int(list[0]) + int(list[0])/8 + 256
	}
	return -1
}

// ticks returns the hundreds of nanoseconds in a span of time Windows gives
func ticks(t windows.Filetime) float64 {
	return float64(uint64(t.HighDateTime)<<32 | uint64(t.LowDateTime))
}
