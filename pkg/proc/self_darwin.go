//go:build darwin

package proc

import (
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

// TASK_VM_INFO flavor for Mach task_info.
const taskVMInfo = 22

// machTask resolves task_info and mach_task_self_ from libSystem once.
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
	// Dereference mach_task_self_ pointer to obtain the Mach task port.
	return info, uintptr(**(**uint32)(unsafe.Pointer(&self)))
})

// ReadSelf reads resident/internal memory via task_info, open fds via /dev/fd, and peak RSS/CPU via getrusage.
func ReadSelf() Self {
	s := unknown()
	if call, port := machTask(); call != 0 {
		// task_vm_info layout (uint64 indices): resident_size=2, internal=6; count is in 32-bit words.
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
