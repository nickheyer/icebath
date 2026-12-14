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

// psWait bounds external ps invocations so wedged mounts cannot block process status checks indefinitely.
const psWait = 3 * time.Second

// StartTime returns the process start timestamp (kernel ticks on Linux, centiseconds via ps elsewhere).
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
	// Force C locale and UTC so ps lstart formatting is consistent.
	ctx, cancel := context.WithTimeout(context.Background(), psWait)
	defer cancel()
	cmd := Helper(ctx, nil, "ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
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

// statFields extracts whitespace-separated fields from /proc/<pid>/stat after the command name.
func statFields(stat string) []string {
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return nil
	}
	return strings.Fields(stat[end+1:])
}

// Running reports whether pid exists in the process table (including zombies).
func Running(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// Zombie reports whether pid is a zombie process.
func Zombie(pid int) bool {
	if pid <= 0 {
		return false
	}
	if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		fields := statFields(string(data))
		return len(fields) > 0 && fields[0] == "Z"
	}
	ctx, cancel := context.WithTimeout(context.Background(), psWait)
	defer cancel()
	out, err := Helper(ctx, nil, "ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
}

// Standing reports whether pid is alive (non-zombie), its start time, and whether start time was readable.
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
