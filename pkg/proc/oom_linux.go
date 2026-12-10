//go:build linux

package proc

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Counts of the processes the kernel killed for lack of memory: in the control group of this process, as oom_kill of its cgroup v2
// memory.events counts them since the group was made, and on the whole computer since it started, as oom_kill of /proc/vmstat counts
// them. A count that can't be read is -1, as the group's is under cgroup v1, and ok is false when neither can be read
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

// What tells apart the control group whose kills OOMKills counts: the inode of its folder, which a group made again, as when a service
// restarts, gets anew along with a count from zero. false where this process has no cgroup v2 group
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

// Folder of the cgroup v2 group that the file of the kind of /proc/self/cgroup names on its 0:: line, under the folder the groups are
// mounted in. false without such a line, or for a path that leads out of that folder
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

// Number the file of the kind of /proc/vmstat or memory.events gives the name on a line of its own, as "name value" or "name: value".
// false where the file can't be read or has no such line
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
