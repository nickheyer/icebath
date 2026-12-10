//go:build windows

package sessions

import (
	"errors"
	"io/fs"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// createFlags is 0 on Windows, where opening new files does not resolve planted symlinks via O_NOFOLLOW.
const createFlags = 0

// access reports why the current user cannot read and write path, or nil if accessible.
func access(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() && info.Mode().Perm()&0o200 == 0 {
		return &fs.PathError{Op: "access", Path: path, Err: errors.New("read-only")}
	}
	return nil
}

// identity returns the volume serial number and file index for path, or (0, 0) if unavailable or zeroed (e.g., network filesystems).
func identity(path string, _ fs.FileInfo) (uint64, uint64) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0
	}
	h, err := windows.CreateFile(name, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return 0, 0
	}
	defer windows.CloseHandle(h)
	var data windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &data); err != nil {
		return 0, 0
	}
	volume, file := uint64(data.VolumeSerialNumber), uint64(data.FileIndexHigh)<<32|uint64(data.FileIndexLow)
	if volume == 0 || file == 0 {
		return 0, 0
	}
	return volume, file
}

// reapOrphans is a no-op on Windows, where parent-process tracking and socket attribution do not support Linux orphan detection.
func (s *store) reapOrphans(string, []holder, time.Duration) []int {
	return nil
}
