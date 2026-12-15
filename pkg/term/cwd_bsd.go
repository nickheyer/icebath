//go:build freebsd || netbsd || openbsd || dragonfly

package term

import "bytes"

// BSD kernels expose process working directories via platform-specific sysctl entries rather than
// Linux-style /proc/<pid>/cwd links (FreeBSD's procfs omits it and is unmounted by default, and
// OpenBSD has no procfs).

// cwdPid returns the running child PID, or 0 once reaped so a recycled PID is never queried.
func (p *Process) cwdPid() int {
	pid := p.Pid()
	if pid <= 0 {
		return 0
	}
	select {
	case <-p.reaped:
		return 0
	default:
	}
	return pid
}

// pathIn extracts the NUL-terminated absolute path from raw, or returns "" if invalid.
func pathIn(raw []byte) string {
	if end := bytes.IndexByte(raw, 0); end >= 0 {
		raw = raw[:end]
	}
	if len(raw) == 0 || raw[0] != '/' {
		return ""
	}
	return string(raw)
}
