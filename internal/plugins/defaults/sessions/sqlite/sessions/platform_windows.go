//go:build windows

package sessions

import (
	"errors"
	"io/fs"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// Windows follows no planted link when a new file is made
const createFlags = 0

// Why this user may not read and write the path, nil when it may: a file marked read-only refuses writes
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

// Volume serial number and file index of the file, which tell one file from another put in its place. Zeros when it can't be opened, or
// when the file system reports zero for either, as some network file systems do, so the pair is unknown and tells nothing about a
// replacement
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

// reapOrphans ends no process on Windows, as upstream reaps on Linux alone. The system keeps no parent that an ended starter hands its
// processes to, and the connections of another process can't be matched to it the way the reap needs, so no holder can be proven an idle
// orphan and every one stays
func (s *store) reapOrphans(string, []holder, time.Duration) []int {
	return nil
}
