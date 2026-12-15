package term

import (
	"os"
	"strconv"
)

// Cwd reads the child process working directory from /proc/<pid>/cwd, or returns "" if unavailable.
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
	dir, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd")
	if err != nil {
		return ""
	}
	return dir
}
