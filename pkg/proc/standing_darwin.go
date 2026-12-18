//go:build darwin

package proc

import (
	"errors"

	"golang.org/x/sys/unix"
)

// startDrift is zero on macOS because sysctl reports exact microsecond start timestamps.
const startDrift = 0

// darwinZombie is SZOMB in macOS sys/proc.h.
const darwinZombie = 5

// StartTime returns the process start time in microseconds since the Unix epoch via sysctl.
func StartTime(pid int) (int64, bool) {
	if pid <= 0 {
		return 0, false
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(info.Proc.P_pid) != pid {
		return 0, false
	}
	return int64(info.Proc.P_starttime.Sec)*1_000_000 + int64(info.Proc.P_starttime.Usec), true
}

// Zombie reports whether pid is a zombie process.
func Zombie(pid int) bool {
	if pid <= 0 {
		return false
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	return err == nil && int(info.Proc.P_pid) == pid && info.Proc.P_stat == darwinZombie
}

// Standing reports whether pid is alive (non-zombie), its start time, and whether start time was readable.
func Standing(pid int) (bool, int64, bool) {
	if !Running(pid) {
		return false, 0, false
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if errors.Is(err, unix.ESRCH) {
		return false, 0, false
	}
	if err != nil || int(info.Proc.P_pid) != pid {
		return true, 0, false
	}
	if info.Proc.P_stat == darwinZombie {
		return false, 0, false
	}
	return true, int64(info.Proc.P_starttime.Sec)*1_000_000 + int64(info.Proc.P_starttime.Usec), true
}
