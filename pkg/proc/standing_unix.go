//go:build !windows

package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Start time of a process, kernel ticks on Linux else ps's lstart in centiseconds
func StartTime(pid int) (int64, bool) {
	if pid <= 0 {
		return 0, false
	}
	if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		fields := statFields(string(data))
		if len(fields) > 19 {
			if ticks, err := strconv.ParseInt(fields[19], 10, 64); err == nil {
				return ticks, true
			}
		}
		return 0, false
	}
	// ps is asked in one language and one time zone, so two readings of one process are the same whatever the settings of the reader
	cmd := Helper(context.Background(), nil, "ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = append(cmd.Env, "LC_ALL=C", "TZ=UTC")
	out, err := cmd.Output()
	text := strings.TrimSpace(string(out))
	if err != nil || text == "" {
		return 0, false
	}
	for _, layout := range []string{"Mon Jan _2 15:04:05 2006", "Mon _2 Jan 15:04:05 2006", "Mon Jan _2 15:04:05 MST 2006"} {
		if t, err := time.ParseInLocation(layout, text, time.UTC); err == nil {
			return t.UnixNano() / 1e7, true
		}
	}
	return 0, false
}

// Fields of /proc/<pid>/stat after the command name, the state first
func statFields(stat string) []string {
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return nil
	}
	return strings.Fields(stat[end+1:])
}

// Whether the process exists, though it may be a zombie
func Running(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// Whether the process exited and waits for its parent to reap it
func Zombie(pid int) bool {
	if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		fields := statFields(string(data))
		return len(fields) > 0 && fields[0] == "Z"
	}
	out, err := Helper(context.Background(), nil, "ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
}

// Whether the process runs and is no zombie, and its start time with whether that could be read, from one read of its stat file where
// this machine has one
func Standing(pid int) (bool, int64, bool) {
	if !Running(pid) {
		return false, 0, false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		if Zombie(pid) {
			return false, 0, false
		}
		start, ok := StartTime(pid)
		return true, start, ok
	}
	fields := statFields(string(data))
	if len(fields) > 0 && fields[0] == "Z" {
		return false, 0, false
	}
	if len(fields) > 19 {
		if ticks, err := strconv.ParseInt(fields[19], 10, 64); err == nil {
			return true, ticks, true
		}
	}
	return true, 0, false
}
