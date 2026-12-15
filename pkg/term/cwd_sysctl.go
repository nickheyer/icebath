//go:build openbsd || netbsd

package term

import (
	"syscall"
	"unsafe"
)

// sysctlPath queries the numeric sysctl mib for a process working directory path, returning "" on
// failure. Numeric MIBs are used directly because Go's sysctl name tables omit process-cwd entries
// on OpenBSD and NetBSD (on OpenBSD, Go routes SYS___SYSCTL through libc).
func sysctlPath(mib []int32) string {
	// Longer than any path: PATH_MAX is 1024 on both systems.
	buf := make([]byte, 4096)
	size := uintptr(len(buf))
	_, _, errno := syscall.Syscall6(syscall.SYS___SYSCTL, uintptr(unsafe.Pointer(unsafe.SliceData(mib))), uintptr(len(mib)),
		uintptr(unsafe.Pointer(unsafe.SliceData(buf))), uintptr(unsafe.Pointer(&size)), 0, 0)
	if errno != 0 || size > uintptr(len(buf)) {
		return ""
	}
	return pathIn(buf[:size])
}
