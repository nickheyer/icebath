//go:build linux

package proc

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// startDrift is zero on Linux because /proc/<pid>/stat reports exact kernel start ticks.
const startDrift = 0

// StartTime returns the process start timestamp in kernel clock ticks from /proc/<pid>/stat.
func StartTime(pid int) (int64, bool) {
	if pid <= 0 {
		return 0, false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, false
	}
	fields := statFields(string(data))
	if len(fields) > 19 {
		if ticks, err := strconv.ParseInt(fields[19], 10, 64); err == nil {
			return ticks, true
		}
	}
	return 0, false
}

// statFields extracts whitespace-separated fields from /proc/<pid>/stat after the command name.
func statFields(stat string) []string {
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return nil
	}
	return strings.Fields(stat[end+1:])
}

// Zombie reports whether pid is a zombie process.
func Zombie(pid int) bool {
	if pid <= 0 {
		return false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	fields := statFields(string(data))
	return len(fields) > 0 && fields[0] == "Z"
}

// Standing reports whether pid is alive (non-zombie), its start time, and whether start time was readable.
func Standing(pid int) (bool, int64, bool) {
	if !Running(pid) {
		return false, 0, false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true, 0, false
	}
	fields := statFields(string(data))
	if len(fields) > 0 {
		switch fields[0] {
		case "Z", "X", "x":
			return false, 0, false
		}
	}
	if len(fields) > 19 {
		if ticks, err := strconv.ParseInt(fields[19], 10, 64); err == nil {
			return true, ticks, true
		}
	}
	return true, 0, false
}
