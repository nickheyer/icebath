package term

import "golang.org/x/sys/unix"

// Cwd returns the child process working directory from the kern.proc.cwd sysctl, which answers with the path itself, or "" if
// unavailable.
func (p *Process) Cwd() string {
	pid := p.cwdPid()
	if pid == 0 {
		return ""
	}
	raw, err := unix.SysctlRaw("kern.proc.cwd", pid)
	if err != nil {
		return ""
	}
	return pathIn(raw)
}
