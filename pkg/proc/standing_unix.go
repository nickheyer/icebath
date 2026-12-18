//go:build !windows

package proc

import (
	"errors"
	"syscall"
)

// Running reports whether pid exists in the process table (including zombies).
func Running(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
