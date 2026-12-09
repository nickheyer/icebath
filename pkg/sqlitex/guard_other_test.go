//go:build !linux && !darwin && !windows && !freebsd && !netbsd && !openbsd && !dragonfly

package sqlitex

import "errors"

// guardStat reports false, because this system gives the guard no way to identify a file
func guardStat(string) (guardFile, bool) { return guardFile{}, false }

// guardFstat reports false, because this system gives the guard no way to identify the file behind a descriptor
func guardFstat(int) (guardFile, bool) { return guardFile{}, false }

// guardFree returns errors.ErrUnsupported, because the guard has no lock on this system
func guardFree(string, guardSpan) (bool, error) { return false, errors.ErrUnsupported }

// on reports whether the listing entry refers to the file, the check the unix guard makes on its descriptor listing
func (d Descriptor) on(file guardFile) bool { return d.Dev == file.dev && d.Ino == file.ino }

// guardStill reports whether the descriptor refers to the file at this moment, which is never the case on this system
func guardStill(fd int, file guardFile) bool {
	now, ok := guardFstat(fd)
	return ok && now == file
}

// guardMatching returns the descriptor numbers in the listing that refer to the file, checked again at this moment, the way the unix
// guard checks its descriptor listing. This system cannot identify the file behind a descriptor, so the result is always empty
func guardMatching(own []Descriptor, file guardFile) []int {
	var out []int
	for _, d := range own {
		if d.on(file) && guardStill(d.FD, file) {
			out = append(out, d.FD)
		}
	}
	return out
}
