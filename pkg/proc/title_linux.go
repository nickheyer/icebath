package proc

import (
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Names the first thread of the process, the leader of its thread group whose name ps and top show: through prctl PR_SET_NAME run on
// that thread where Main keeps it apart, otherwise through the leader's comm file, which names it from any thread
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
