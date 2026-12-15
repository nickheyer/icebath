package term

import (
	"encoding/binary"

	"golang.org/x/sys/unix"
)

// kinfoPathAt is where the path starts in the struct kinfo_file the kernel answers with: the struct is KINFO_FILE_SIZE (1392)
// bytes on every architecture and its last field is the path, of PATH_MAX (1024) bytes.
const kinfoPathAt = 1392 - 1024

// Cwd returns the child process working directory from the kern.proc.cwd sysctl, or "" if unavailable.
func (p *Process) Cwd() string {
	pid := p.cwdPid()
	if pid == 0 {
		return ""
	}
	raw, err := unix.SysctlRaw("kern.proc.cwd", pid)
	if err != nil || len(raw) <= kinfoPathAt {
		return ""
	}
	// The first field is kf_structsize as filled by the kernel, which may be truncated to the path length.
	size := int(binary.NativeEndian.Uint32(raw))
	if size <= kinfoPathAt {
		return ""
	}
	if size < len(raw) {
		raw = raw[:size]
	}
	return pathIn(raw[kinfoPathAt:])
}
