//go:build windows

package runner

import (
	"os"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Facts of the regular file at the path, through links, its version taken first. false for a path that is no regular file or can't be
// looked at. Windows keeps no time of change of the file apart from that of its bytes, so its version tells a whole write by the file being
// another
func factsOf(path string) (facts, bool) {
	version, settled := fsx.Settled(path)
	info, err := os.Stat(path)
	if err != nil || version == "" || !info.Mode().IsRegular() {
		return facts{}, false
	}
	return facts{version: version, settled: settled, modified: info.ModTime()}, true
}
