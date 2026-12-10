//go:build windows

package sqlitex

import (
	"errors"

	"golang.org/x/sys/windows"
)

// guardStat returns the volume serial and file index for path using a zero-access shared handle.
func guardStat(path string) (guardFile, bool) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return guardFile{}, false
	}
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	h, err := windows.CreateFile(name, 0, share, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return guardFile{}, false
	}
	defer windows.CloseHandle(h)
	return guardFstat(int(h))
}

// guardFree reports whether an exclusive lock can be acquired on span in path without contention.
func guardFree(path string, span guardSpan) (bool, error) {
	h, _, err := guardOpen(path)
	if err != nil {
		return false, err
	}
	defer windows.CloseHandle(h)
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	err = windows.LockFileEx(h, flags, 0, uint32(span.length), 0, guardOverlapped(span.start))
	switch {
	case errors.Is(err, windows.ERROR_LOCK_VIOLATION):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, windows.UnlockFileEx(h, 0, uint32(span.length), 0, guardOverlapped(span.start))
}

// on reports whether d refers to file.
func (d Descriptor) on(file guardFile) bool { return d.Dev == file.dev && d.Ino == file.ino }

// guardStill reports whether handle fd currently refers to file.
func guardStill(fd int, file guardFile) bool {
	now, ok := guardFstat(fd)
	return ok && now == file
}

// guardMatching filters own to handles still referring to file, skipping reused handle values.
func guardMatching(own []Descriptor, file guardFile) []int {
	var out []int
	for _, d := range own {
		if d.on(file) && guardStill(d.FD, file) {
			out = append(out, d.FD)
		}
	}
	return out
}
