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

// halfMemory returns half of host memory in MB (clamped between 64 MB and 4 GB), bounded by this process's cgroup limit.
func halfMemory() any {
	return int(MemoryBound() >> 20)
}

// MemoryBound returns, in bytes, the most memory a background command's own scope may be given without widening what this process may
// use: the least of this process's cgroup v2 memory limit and half of this machine's memory, kept between 64 MiB and 4 GiB, or 1 GiB
// when neither can be read. It is read anew each time, so a limit changed while the server runs counts.
func MemoryBound() int64 {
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
		return unread
	}
	return slices.Min(candidates)
}

// cgroupMemory returns memory.max for this process's cgroup v2, or false if unavailable or unlimited.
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
		n, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(string(raw), "\ufeff")), 10, 64)
		return n, err == nil && n >= 0
	}
	return 0, false
}
