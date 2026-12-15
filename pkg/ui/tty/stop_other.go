//go:build freebsd || netbsd || openbsd || dragonfly || solaris || aix

package tty

import (
	"errors"
	"os"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nickheyer/icebath/v2/pkg/term"
)

// stopDefault suspends the process group with SIGSTOP and returns a no-op restore function. Resetting SIGTSTP to SIG_DFL via raw
// syscalls varies across these platforms and sometimes requires libc, so SIGSTOP is used directly because it cannot be caught and
// the shell still sees a stopped job.
func stopDefault() (func() error, error) {
	if err := unix.Kill(0, unix.SIGSTOP); err != nil {
		return nil, err
	}
	return func() error { return nil }, nil
}

// processes caches the last PID-to-PPID table snapshot briefly while walking parent processes.
var processes struct {
	sync.Mutex
	read  time.Time
	table map[int]int
}

// parentOf returns the parent PID for pid, using os.Getppid for the current process and a cached term.Processes table for other
// processes.
func parentOf(pid int) (int, error) {
	if pid == os.Getpid() {
		return os.Getppid(), nil
	}
	processes.Lock()
	defer processes.Unlock()
	if processes.table == nil || time.Since(processes.read) > time.Second {
		processes.table, processes.read = term.Processes(), time.Now()
	}
	parent, ok := processes.table[pid]
	if !ok {
		return 0, errors.New("tty: no parent known for pid " + strconv.Itoa(pid))
	}
	return parent, nil
}
