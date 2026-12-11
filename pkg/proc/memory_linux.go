//go:build linux

package proc

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// ReadMemory reads /proc/meminfo, capping total and available memory by any active cgroup limits, and reports swap in use.
func ReadMemory() (Memory, bool) {
	return measured("/proc/meminfo", cgroups("/proc/self/cgroup", "/sys/fs/cgroup"))
}

// measured parses meminfo and applies cgroup memory limits.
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
		// Fallback for older kernels without MemAvailable.
		available = info["MemFree"] + info["Buffers"] + info["Cached"]
	}
	memory := Memory{Total: total, Available: min(available, total), Swap: -1}
	if swapTotal, ok := info["SwapTotal"]; ok {
		if swapFree, ok := info["SwapFree"]; ok {
			memory.Swap = max(swapTotal-swapFree, 0)
		}
	}
	for _, g := range groups {
		limit, ok := number(filepath.Join(g.folder, g.limit))
		if !ok || limit <= 0 {
			continue
		}
		used, _ := number(filepath.Join(g.folder, g.used))
		// Subtract reclaimable file cache since it can be freed under memory pressure.
		used = max(used-reclaimable(g), 0)
		memory.Total = min(memory.Total, limit)
		memory.Available = min(memory.Available, max(limit-used, 0))
	}
	return memory, true
}

// cgroup describes a v1 or v2 cgroup directory and its memory limit, usage, and cache stat keys.
type cgroup struct {
	folder, limit, used, cache string
}

// reclaimable reads the reclaimable file cache bytes from a cgroup's memory.stat.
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

// cgroups returns the cgroup hierarchy from the process's own v2 and v1 memory cgroups up to the mount root.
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

// number parses a byte limit from a cgroup file, returning false for "max" or read errors.
func number(path string) (int64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	return n, err == nil
}
