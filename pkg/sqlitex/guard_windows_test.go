//go:build windows

package sqlitex

import (
	"errors"

	"golang.org/x/sys/windows"
)

// guardStat identifies the file at path through a handle opened with zero access rights that shares everything. It reports false when
// the file is not there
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

// guardFree reports whether a new lock owner could take an exclusive lock on the span in the file at path at this moment. A process
// closing the database must take that lock on the shared range before it removes the log. guardFree takes and gives back an exclusive
// lock through a new handle, which Windows refuses while any other handle has a lock in the span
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

// on reports whether the listing entry refers to the file. The unix guard matches its descriptor listing with it, and the tests run the
// same check here on Windows handles
func (d Descriptor) on(file guardFile) bool { return d.Dev == file.dev && d.Ino == file.ino }

// guardStill reports whether the handle, passed as an int, refers to the file at this moment
func guardStill(fd int, file guardFile) bool {
	now, ok := guardFstat(fd)
	return ok && now == file
}

// guardMatching returns the numbers in the listing that refer to the file, checked again at this moment, the way the unix guard checks
// its descriptor listing. A number closed and opened again since the listing may refer to another file now, so guardMatching leaves that
// number out
func guardMatching(own []Descriptor, file guardFile) []int {
	var out []int
	for _, d := range own {
		if d.on(file) && guardStill(d.FD, file) {
			out = append(out, d.FD)
		}
	}
	return out
}
