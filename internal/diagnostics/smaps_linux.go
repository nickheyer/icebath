//go:build linux

package diagnostics

import (
	"os"
	"strings"
)

// smapsRollup returns /proc/self/smaps_rollup on Linux to distinguish Go runtime memory from C/mmap memory, or "" if unavailable.
func smapsRollup() string {
	data, err := os.ReadFile("/proc/self/smaps_rollup")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}
