//go:build darwin

package proc

import (
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

// taskVMInfo is the task_info flavor that fills a task_vm_info record
const taskVMInfo = 22

// machTask finds task_info in libSystem and reads the port for this task, which the library keeps in mach_task_self_. Both are zero when
// either can't be found
var machTask = sync.OnceValues(func() (call, port uintptr) {
	lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return 0, 0
	}
	info, err := purego.Dlsym(lib, "task_info")
	if err != nil || info == 0 {
		return 0, 0
	}
	self, err := purego.Dlsym(lib, "mach_task_self_")
	if err != nil || self == 0 {
		return 0, 0
	}
	// The symbol points to a 32-bit variable that the library sets before any Go code runs
	return info, uintptr(**(**uint32)(unsafe.Pointer(&self)))
})

// ReadSelf reads the figures macOS reports about this process. task_info gives the memory resident now and the anonymous part of it,
// which the kernel calls internal memory. /dev/fd lists the descriptors open. getrusage gives the processor time and the most memory ever
// resident, which it counts in bytes
func ReadSelf() Self {
	s := unknown()
	if call, port := machTask(); call != 0 {
		// task_vm_info in 64-bit words: resident_size is the third word and internal the seventh, and the count is in 32-bit words
		var info [64]uint64
		count := uint32(len(info) * 2)
		done, _, _ := purego.SyscallN(call, port, taskVMInfo, uintptr(unsafe.Pointer(&info[0])), uintptr(unsafe.Pointer(&count)))
		if int32(done) == 0 && count >= 14 {
			s.Resident, s.Anonymous = int64(info[2]), int64(info[6])
		}
	}
	s.Files = openIn("/dev/fd")
	var r unix.Rusage
	if unix.Getrusage(unix.RUSAGE_SELF, &r) == nil {
		if r.Maxrss > 0 {
			s.Peak = int64(r.Maxrss)
		}
		s.User = float64(r.Utime.Sec) + float64(r.Utime.Usec)/1e6
		s.System = float64(r.Stime.Sec) + float64(r.Stime.Usec)/1e6
	}
	return s
}
