//go:build !windows

package term

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

func killPID(pid int) error {
	return syscall.Kill(pid, syscall.SIGKILL)
}

// Processes returns a map of live PID to parent PID (excluding zombies) from /proc or ps, or an empty map on failure.
func Processes() map[int]int {
	table := map[int]int{}
	if entries, err := os.ReadDir("/proc"); err == nil {
		for _, entry := range entries {
			pid, err := strconv.Atoi(entry.Name())
			if err != nil {
				continue
			}
			data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
			if err != nil {
				continue
			}
			// Command name is wrapped in parentheses and may contain spaces, so parse fields after the last ')'.
			stat := string(data)
			end := strings.LastIndexByte(stat, ')')
			if end < 0 {
				continue
			}
			fields := strings.Fields(stat[end+1:])
			if len(fields) < 2 || fields[0] == "Z" {
				continue
			}
			if ppid, err := strconv.Atoi(fields[1]); err == nil {
				table[pid] = ppid
			}
		}
		return table
	}
	out, err := proc.Helper(context.Background(), nil, "ps", "-axo", "pid=,ppid=,stat=").Output()
	if err != nil {
		return table
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || len(fields) >= 3 && strings.HasPrefix(fields[2], "Z") {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		if err1 == nil && err2 == nil {
			table[pid] = ppid
		}
	}
	return table
}
