//go:build linux

package proc

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// OOMKills returns cumulative OOM kill counts for the current cgroup v2 and the host (/proc/vmstat).
// Unreadable counts are -1; ok is false only if both are unreadable.
func OOMKills() (group, host int64, ok bool) {
	group, host = -1, -1
	if folder, found := ownGroup("/proc/self/cgroup", "/sys/fs/cgroup"); found {
		if n, read := statCount(filepath.Join(folder, "memory.events"), "oom_kill"); read {
			group = n
		}
	}
	if n, read := statCount("/proc/vmstat", "oom_kill"); read {
		host = n
	}
	return group, host, group >= 0 || host >= 0
}

// OOMGroup returns the current cgroup v2 directory inode to detect cgroup recreation across restarts.
func OOMGroup() (uint64, bool) {
	folder, found := ownGroup("/proc/self/cgroup", "/sys/fs/cgroup")
	if !found {
		return 0, false
	}
	info, err := os.Stat(folder)
	if err != nil {
		return 0, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Ino == 0 {
		return 0, false
	}
	return uint64(stat.Ino), true
}

// ownGroup resolves the cgroup v2 directory path from a cgroup file's 0:: entry.
func ownGroup(self, mounted string) (string, bool) {
	data, err := os.ReadFile(self)
	if err != nil {
		return "", false
	}
	for line := range strings.Lines(string(data)) {
		path, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "0::")
		if !ok || strings.TrimSpace(path) == "" {
			continue
		}
		folder := filepath.Join(mounted, strings.TrimSpace(path))
		if folder != mounted && !strings.HasPrefix(folder, mounted+string(filepath.Separator)) {
			return "", false
		}
		return folder, true
	}
	return "", false
}

// statCount parses a non-negative integer value for key from a key-value stats file.
func statCount(path, name string) (int64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(strings.Replace(line, ":", " ", 1))
		if len(fields) < 2 || fields[0] != name {
			continue
		}
		n, err := strconv.ParseInt(fields[1], 10, 64)
		return n, err == nil && n >= 0
	}
	return 0, false
}
