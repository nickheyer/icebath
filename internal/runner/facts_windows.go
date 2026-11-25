//go:build windows

package runner

import (
	"os"
)

// A file as the system knows it, a whole write through a file renamed over it giving another
type identity struct {
	file os.FileInfo
}

func (i identity) same(other identity) bool {
	return i.file != nil && other.file != nil && os.SameFile(i.file, other.file)
}

// Facts of the regular file at the path, through links; false for a path that is no regular file or can't be looked at. Windows keeps no
// time of change of the file apart from that of its bytes, so a whole write is told by the file being another
func factsOf(path string) (facts, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return facts{}, false
	}
	// The identity is taken now, while the file at the path is the one looked at, rather than when it is first compared
	os.SameFile(info, info)
	return facts{id: identity{file: info}, size: info.Size(), modified: info.ModTime()}, true
}
