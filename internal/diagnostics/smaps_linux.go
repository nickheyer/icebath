//go:build linux

package diagnostics

import (
	"os"
	"strings"
)

// The sums of the memory mappings of the process as Linux keeps them, which tell the memory of the Go runtime from that of C code and files;
// empty where the kernel keeps none
func smapsRollup() string {
	data, err := os.ReadFile("/proc/self/smaps_rollup")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}
