package proc

import (
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// retitle sets the thread group leader name via prctl(PR_SET_NAME) on the initial thread or /proc/self/comm.
func retitle(name string) bool {
	set := func() bool {
		buf, err := unix.BytePtrFromString(name)
		return err == nil && unix.Prctl(unix.PR_SET_NAME, uintptr(unsafe.Pointer(buf)), 0, 0, 0) == nil
	}
	taken := false
	if onFirst(func() { taken = set() }) {
		return taken
	}
	return os.WriteFile("/proc/self/comm", []byte(name), 0) == nil
}
