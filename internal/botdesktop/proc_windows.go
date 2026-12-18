//go:build windows

package botdesktop

import (
	"errors"
	"os"
	"syscall"
)

var errUnsupported = errors.New("The agent desktop is only supported on Linux.")

func pgid(int) (int, error) { return 0, errUnsupported }

func sessionAttr() *syscall.SysProcAttr { return nil }

const sigterm = syscall.SIGTERM

func root() bool { return false }

// reap reads the launcher as ended at once with an unknown exit code, starting nothing: no launcher starts on Windows, since the agent
// desktop runs only on Linux.
func (d *Desktop) reap(*os.Process) *reaper {
	r := &reaper{exited: make(chan struct{}), code: -1}
	close(r.exited)
	return r
}
