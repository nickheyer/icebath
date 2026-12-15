package term

import (
	"os"
	"strconv"
)

// Cwd reads the child process working directory from /proc/<pid>/path/cwd, or returns "" if
// unavailable (/proc/<pid>/cwd is a directory rather than a readable symlink on Solaris/illumos).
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
	dir, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/path/cwd")
	if err != nil {
		return ""
	}
	return dir
}
