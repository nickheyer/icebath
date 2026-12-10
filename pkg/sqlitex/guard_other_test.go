//go:build !linux && !darwin && !windows && !freebsd && !netbsd && !openbsd && !dragonfly

package sqlitex

import "errors"

// guardStat always returns false on unsupported platforms.
func guardStat(string) (guardFile, bool) { return guardFile{}, false }

// guardFstat always returns false on unsupported platforms.
func guardFstat(int) (guardFile, bool) { return guardFile{}, false }

// guardFree returns errors.ErrUnsupported on platforms without guard locking.
func guardFree(string, guardSpan) (bool, error) { return false, errors.ErrUnsupported }

// on reports whether d refers to file.
func (d Descriptor) on(file guardFile) bool { return d.Dev == file.dev && d.Ino == file.ino }

// guardStill reports whether fd currently refers to file (always false here).
func guardStill(fd int, file guardFile) bool {
	now, ok := guardFstat(fd)
	return ok && now == file
}

// guardMatching filters own to descriptors still referring to file (always empty here).
func guardMatching(own []Descriptor, file guardFile) []int {
	var out []int
	for _, d := range own {
		if d.on(file) && guardStill(d.FD, file) {
			out = append(out, d.FD)
		}
	}
	return out
}
