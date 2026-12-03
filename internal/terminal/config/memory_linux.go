//go:build linux

package config

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// halfMemory returns the cap in MB that a background command's scope gets when the setting is empty.
// It is half this computer's memory from 64 MB to 4 GB, kept under this process's own cgroup limit.
func halfMemory() any {
	const least, most, unread = 64 << 20, 4 << 30, 1 << 30
	var candidates []int64
	if limit, ok := cgroupMemory(); ok && limit >= least {
		candidates = append(candidates, limit)
	}
	var info unix.Sysinfo_t
	if unix.Sysinfo(&info) == nil {
		candidates = append(candidates, min(most, max(least, int64(info.Totalram)*int64(info.Unit)/2)))
	}
	if len(candidates) == 0 {
		return int(unread >> 20)
	}
	return int(slices.Min(candidates) >> 20)
}

// cgroupMemory returns memory.max from the cgroup v2 this process runs in, false when it can't be read or is unlimited.
func cgroupMemory() (int64, bool) {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		relative, ok := strings.CutPrefix(line, "0::")
		if !ok {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", strings.TrimLeft(relative, "/"), "memory.max"))
		if err != nil {
			return 0, false
		}
		n, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		return n, err == nil && n >= 0
	}
	return 0, false
}
