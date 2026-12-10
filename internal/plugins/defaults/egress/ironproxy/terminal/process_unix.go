//go:build !windows

package terminal

import (
	"errors"
	"os"
	"strconv"
	"syscall"
)

// openNoFollow opens path with O_NOFOLLOW to reject symlinks.
func openNoFollow(path string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flag|syscall.O_NOFOLLOW, perm)
}

// owner returns the file owner's UID and reports whether it matches the current user.
func owner(f *os.File) (string, bool, error) {
	info, err := f.Stat()
	if err != nil {
		return "", false, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", false, errors.New("filesystem did not report a file owner")
	}
	return strconv.FormatUint(uint64(st.Uid), 10), int(st.Uid) == os.Getuid(), nil
}

func terminate(p *os.Process) error {
	return p.Signal(syscall.SIGTERM)
}

// exists reports whether a process with pid is running.
func exists(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// signal sends SIGTERM (or SIGKILL when kill is true) to pid.
func signal(pid int, kill bool) error {
	sig := syscall.SIGTERM
	if kill {
		sig = syscall.SIGKILL
	}
	return syscall.Kill(pid, sig)
}

// gone reports whether err indicates the target process no longer exists.
func gone(err error) bool {
	return errors.Is(err, syscall.ESRCH)
}
