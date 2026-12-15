package term

// Cwd returns the child process working directory from the kern.proc_cwd sysctl (CTL_KERN 1, KERN_PROC_CWD 78, then the process),
// or "" if unavailable.
func (p *Process) Cwd() string {
	pid := p.cwdPid()
	if pid == 0 {
		return ""
	}
	return sysctlPath([]int32{1, 78, int32(pid)})
}
