//go:build linux

package proc

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Memory of this computer as /proc/meminfo tells it, the bound of each control group this process runs in lowering both where one is
// set; false where it can't be read
func ReadMemory() (Memory, bool) {
	return measured("/proc/meminfo", cgroups("/proc/self/cgroup", "/sys/fs/cgroup"))
}

// Memory as a file of the kind of /proc/meminfo tells it, lowered by the bounds of the control groups
func measured(meminfo string, groups []cgroup) (Memory, bool) {
	data, err := os.ReadFile(meminfo)
	if err != nil {
		return Memory{}, false
	}
	info := map[string]int64{}
	for line := range strings.Lines(string(data)) {
		name, rest, ok := strings.Cut(line, ":")
		fields := strings.Fields(rest)
		if !ok || len(fields) == 0 {
			continue
		}
		if kb, err := strconv.ParseInt(fields[0], 10, 64); err == nil {
			info[name] = kb << 10
		}
	}
	total := info["MemTotal"]
	if total <= 0 {
		return Memory{}, false
	}
	available, ok := info["MemAvailable"]
	if !ok {
		// A kernel too old to say: what is free, and the caches it lets go of
		available = info["MemFree"] + info["Buffers"] + info["Cached"]
	}
	memory := Memory{Total: total, Available: min(available, total)}
	for _, g := range groups {
		limit, ok := number(filepath.Join(g.folder, g.limit))
		if !ok || limit <= 0 {
			continue
		}
		used, _ := number(filepath.Join(g.folder, g.used))
		// What a group uses counts the file cache it gives back as soon as memory runs short, which is free for new work
		used = max(used-reclaimable(g), 0)
		memory.Total = min(memory.Total, limit)
		memory.Available = min(memory.Available, max(limit-used, 0))
	}
	return memory, true
}

// A control group that may bound the memory of this process: its folder, its files of the bound and of what it uses, and the name its
// memory.stat counts the file cache it lets go of under
type cgroup struct {
	folder, limit, used, cache string
}

// Bytes of file cache a control group lets go of as soon as memory runs short, as its memory.stat counts them; zero where it can't be read
func reclaimable(g cgroup) int64 {
	data, err := os.ReadFile(filepath.Join(g.folder, "memory.stat"))
	if err != nil {
		return 0
	}
	for line := range strings.Lines(string(data)) {
		if name, value, ok := strings.Cut(strings.TrimSpace(line), " "); ok && name == g.cache {
			n, _ := strconv.ParseInt(value, 10, 64)
			return n
		}
	}
	return 0
}

// Control groups the memory of this process may be bounded by, of v2 and of the memory controller of v1, each from the group the file
// of the kind of /proc/self/cgroup names up to the root it is mounted at, under the folder control groups are mounted in. A group whose
// folder is not mounted here, such as one of the computer seen from inside a container, is passed over, as its files can't be read
func cgroups(self, mounted string) []cgroup {
	unified := cgroup{folder: mounted, limit: "memory.max", used: "memory.current", cache: "inactive_file"}
	legacy := cgroup{folder: filepath.Join(mounted, "memory"), limit: "memory.limit_in_bytes", used: "memory.usage_in_bytes",
		cache: "total_inactive_file"}
	own := map[cgroup]string{unified: "/", legacy: "/"}
	if data, err := os.ReadFile(self); err == nil {
		for line := range strings.Lines(string(data)) {
			parts := strings.SplitN(strings.TrimSpace(line), ":", 3)
			switch {
			case len(parts) != 3:
			case parts[0] == "0" && parts[1] == "":
				own[unified] = parts[2]
			case slices.Contains(strings.Split(parts[1], ","), "memory"):
				own[legacy] = parts[2]
			}
		}
	}
	var out []cgroup
	for _, root := range []cgroup{unified, legacy} {
		folder := filepath.Join(root.folder, own[root])
		if folder != root.folder && !strings.HasPrefix(folder, root.folder+"/") {
			folder = root.folder
		}
		for {
			out = append(out, cgroup{folder: folder, limit: root.limit, used: root.used, cache: root.cache})
			if folder == root.folder {
				break
			}
			folder = filepath.Dir(folder)
		}
	}
	return out
}

// What a file of a control group holds as a number of bytes, false where it can't be read or holds max, which bounds nothing
func number(path string) (int64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	return n, err == nil
}
