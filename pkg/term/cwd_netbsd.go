package term

// Cwd returns the child process working directory from the kern.proc_args sysctl (CTL_KERN 1, KERN_PROC_ARGS 48, the process, then
// KERN_PROC_CWD 6), or "" if unavailable.
func (p *Process) Cwd() string {
	pid := p.cwdPid()
	if pid == 0 {
		return ""
	}
	return sysctlPath([]int32{1, 48, int32(pid), 6})
}
