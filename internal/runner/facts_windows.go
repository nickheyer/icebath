//go:build windows

package runner

import (
	"os"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// factsOf returns metadata for the regular file at path (following symlinks), or false if missing or not a regular file. Windows does not
// track inode ctime separately from content mtime, so version distinguishes atomic replacements.
func factsOf(path string) (facts, bool) {
	version, settled := fsx.Settled(path)
	info, err := os.Stat(path)
	if err != nil || version == "" || !info.Mode().IsRegular() {
		return facts{}, false
	}
	return facts{version: version, settled: settled, modified: info.ModTime()}, true
}
