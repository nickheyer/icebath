package term

import (
	"bytes"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	darwinPidInfo   = 2
	darwinVnodeInfo = 9
	darwinVnodeSize = 2352
	darwinCwdPathAt = 152
	darwinMaxPath   = 1024
)

// Cwd returns the child process working directory via proc_info on macOS, or "" if unavailable.
func (p *Process) Cwd() string {
	pid := p.Pid()
	if pid <= 0 {
		return ""
	}
	select {
	case <-p.reaped:
		return ""
	default:
	}
	buf := make([]byte, darwinVnodeSize)
	n, _, errno := unix.Syscall6(unix.SYS_PROC_INFO, darwinPidInfo, uintptr(pid), darwinVnodeInfo, 0,
		uintptr(unsafe.Pointer(unsafe.SliceData(buf))), uintptr(len(buf)))
	if errno != 0 || int(n) <= darwinCwdPathAt {
		return ""
	}
	raw := buf[darwinCwdPathAt:min(int(n), darwinCwdPathAt+darwinMaxPath)]
	if end := bytes.IndexByte(raw, 0); end >= 0 {
		raw = raw[:end]
	}
	return string(raw)
}
