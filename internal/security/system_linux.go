package security

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// mounted reports whether path resides on a persistent mount rather than overlay, tmpfs, or aufs.
func mounted(path string) bool {
	target := fsx.Resolved(path)
	data, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		return true
	}
	best, kind := "", ""
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 3 {
			continue
		}
		point := filepath.Clean(strings.ReplaceAll(fields[1], `\040`, " "))
		if fsx.Within(target, point) && len(point) >= len(best) {
			best, kind = point, fields[2]
		}
	}
	if best == "" {
		return true
	}
	return kind != "overlay" && kind != "tmpfs" && kind != "aufs"
}
