//go:build windows

package proc

import (
	"errors"

	"golang.org/x/sys/windows"
)

// startDrift is zero on Windows because GetProcessTimes reports exact creation timestamps.
const startDrift = 0

// StartTime returns the process creation time in 100-nanosecond intervals since 1601.
func StartTime(pid int) (int64, bool) {
	if pid <= 0 {
		return 0, false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return 0, false
	}
	defer windows.CloseHandle(h)
	var created, exited, kernel, user windows.Filetime
	if windows.GetProcessTimes(h, &created, &exited, &kernel, &user) != nil {
		return 0, false
	}
	return int64(created.HighDateTime)<<32 | int64(created.LowDateTime), true
}

// Running reports whether pid is still active.
func Running(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return errors.Is(err, windows.ERROR_ACCESS_DENIED)
	}
	defer windows.CloseHandle(h)
	var code uint32
	return windows.GetExitCodeProcess(h, &code) == nil && code == stillActive
}

// Zombie always returns false on Windows.
func Zombie(int) bool { return false }

// Standing reports whether pid is running, its start time, and whether start time was readable.
func Standing(pid int) (bool, int64, bool) {
	if !Running(pid) {
		return false, 0, false
	}
	start, ok := StartTime(pid)
	return true, start, ok
}
