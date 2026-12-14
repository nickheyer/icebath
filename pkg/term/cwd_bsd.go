//go:build freebsd || netbsd || openbsd || dragonfly

package term

import (
	"os"
	"strconv"
)

// Cwd returns the child process working directory from /proc when mounted, or "" if unavailable.
func (p *Process) Cwd() string {
	pid := p.Pid()
	if pid <= 0 {
		return ""
	}
	select {
	case <-p.done:
		return ""
	default:
	}
	dir, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd")
	if err != nil {
		return ""
	}
	return dir
}
