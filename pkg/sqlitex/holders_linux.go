//go:build linux

package sqlitex

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Other processes of this computer holding the database, or a journal of it, open, by pid. None when the scan finds none or can't look
func Holders(path string) []int {
	family := map[string]bool{}
	resolved := fsx.Resolved(path)
	for _, sidecar := range append([]string{""}, sidecars...) {
		family[resolved+sidecar] = true
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	own := os.Getpid()
	var out []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == own {
			continue
		}
		fds := filepath.Join("/proc", entry.Name(), "fd")
		links, err := os.ReadDir(fds)
		if err != nil {
			continue
		}
		for _, link := range links {
			target, err := os.Readlink(filepath.Join(fds, link.Name()))
			if err == nil && family[strings.TrimSuffix(target, " (deleted)")] {
				out = append(out, pid)
				break
			}
		}
	}
	return out
}
