//go:build darwin

package proc

import (
	"runtime"
	"unsafe"

	"github.com/ebitengine/purego"
)

// retitle sets the current macOS thread name via pthread_setname_np.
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
