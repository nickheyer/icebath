//go:build darwin

package proc

import (
	"runtime"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Names the thread that asks through pthread_setname_np of the system's libc, as alpha does; the name of the process itself, which ps
// shows, stays its program file's on macOS. False when the library or the call can't be reached
func retitle(name string) (taken bool) {
	defer func() {
		if recover() != nil {
			taken = false
		}
	}()
	libc, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return false
	}
	set, err := purego.Dlsym(libc, "pthread_setname_np")
	if err != nil || set == 0 {
		return false
	}
	buf := append([]byte(name), 0)
	status, _, _ := purego.SyscallN(set, uintptr(unsafe.Pointer(&buf[0])))
	runtime.KeepAlive(buf)
	return status == 0
}
