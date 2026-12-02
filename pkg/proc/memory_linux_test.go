//go:build linux

package proc

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

const gib = int64(1) << 30

// Writes files under a folder of the test, each by its path under it
func write(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// A count of bytes as the files of a control group write it
func bytesOf(n int64) string { return strconv.FormatInt(n, 10) + "\n" }

// What /proc/meminfo says of a computer with that much memory and that much of it free for new work
func meminfo(total, available int64) string {
	return "MemTotal:       " + strconv.FormatInt(total>>10, 10) + " kB\nMemFree:        1024 kB\nMemAvailable:   " +
		strconv.FormatInt(available>>10, 10) + " kB\n"
}

// The file cache a group gives back as soon as memory runs short is free for new work: a group that holds 39 of the 44 GiB it may, 7 of
// them such cache, has 12 free, not 5
func TestFileCacheAGroupGivesBackIsFreeForNewWork(t *testing.T) {
	root := t.TempDir()
	scope := "sys/user.slice/app.scope/"
	write(t, root, map[string]string{
		"meminfo":                       meminfo(64*gib, 39*gib),
		"self":                          "0::/user.slice/app.scope\n",
		"sys/user.slice/memory.max":     "max\n",
		"sys/user.slice/memory.current": bytesOf(50 * gib),
		scope + "memory.max":            bytesOf(44 * gib),
		scope + "memory.current":        bytesOf(39 * gib),
		scope + "memory.stat":           "anon " + bytesOf(20*gib) + "inactive_file " + bytesOf(7*gib) + "active_file " + bytesOf(2*gib),
	})
	memory, ok := measured(filepath.Join(root, "meminfo"), cgroups(filepath.Join(root, "self"), filepath.Join(root, "sys")))
	if !ok || memory.Total != 44*gib || memory.Available != 12*gib {
		t.Errorf("the memory reads %d GiB with %d free: %v, want 44 with 12", memory.Total/gib, memory.Available/gib, ok)
	}
}

func TestGroupThatBoundsNothingLeavesTheMemoryOfTheComputer(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{
		"meminfo":                   meminfo(64*gib, 39*gib),
		"self":                      "0::/user.slice\n",
		"sys/memory.max":            "max\n",
		"sys/user.slice/memory.max": "max\n",
	})
	memory, ok := measured(filepath.Join(root, "meminfo"), cgroups(filepath.Join(root, "self"), filepath.Join(root, "sys")))
	if !ok || memory.Total != 64*gib || memory.Available != 39*gib {
		t.Errorf("the memory reads %d GiB with %d free: %v, want 64 with 39", memory.Total/gib, memory.Available/gib, ok)
	}
	if _, ok := measured(filepath.Join(root, "none"), nil); ok {
		t.Error("memory that can't be read is told as read")
	}
}

// The tightest of the groups above this process bounds it, a group of the first version of control groups as one of the second
func TestTightestGroupAboveBoundsTheMemory(t *testing.T) {
	root := t.TempDir()
	scope, box := "sys/user.slice/app.scope/", "sys/memory/docker/box/"
	write(t, root, map[string]string{
		"meminfo":                          meminfo(64*gib, 39*gib),
		"self":                             "5:cpu,memory:/docker/box\n0::/user.slice/app.scope\n",
		"sys/memory.max":                   "max\n",
		"sys/user.slice/memory.max":        bytesOf(16 * gib),
		"sys/user.slice/memory.current":    bytesOf(6 * gib),
		"sys/user.slice/memory.stat":       "inactive_file " + bytesOf(1*gib),
		scope + "memory.max":               bytesOf(44 * gib),
		scope + "memory.current":           bytesOf(4 * gib),
		box + "memory.limit_in_bytes":      bytesOf(8 * gib),
		box + "memory.usage_in_bytes":      bytesOf(5 * gib),
		box + "memory.stat":                "total_inactive_file " + bytesOf(2*gib),
		"sys/memory/memory.limit_in_bytes": bytesOf(1 << 62),
		"sys/memory/memory.usage_in_bytes": bytesOf(5 * gib),
	})
	memory, ok := measured(filepath.Join(root, "meminfo"), cgroups(filepath.Join(root, "self"), filepath.Join(root, "sys")))
	// The box may hold 8 GiB and holds 5, 2 of them cache it gives back
	if !ok || memory.Total != 8*gib || memory.Available != 5*gib {
		t.Errorf("the memory reads %d GiB with %d free: %v, want 8 with 5", memory.Total/gib, memory.Available/gib, ok)
	}
}
