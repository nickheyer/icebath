//go:build windows

package install

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/windows"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// replace backs up the running binary and renames staged into place with write-through, rolling back on failure.
func replace(staged, program string) (string, error) {
	if _, err := os.Lstat(program); os.IsNotExist(err) {
		return "", move(staged, program)
	}
	aside := program + asideMark + strconv.FormatInt(time.Now().UnixNano(), 10)
	if err := move(program, aside); err != nil {
		return "", err
	}
	if err := move(staged, program); err != nil {
		if back := move(aside, program); back != nil {
			return aside, err
		}
		return "", err
	}
	return aside, nil
}

// removable reports whether path can be deleted now. Windows refuses to delete a backup that a running process still executes, and the
// file system refuses it only when the file is marked for deletion: an open with delete access succeeds for a running image, and an
// open for writing also fails for reasons a deletion ignores. So the mark is set and cleared again on one handle, which deletes
// nothing. The mark belongs to the file and any handle can clear it, so the caller holds the backups lock (keepBackups) and no other
// look, sweep, swap, restore or discard in any icebath process runs in between. A read-only file counts, since os.Remove clears that
// attribute before it deletes.
func removable(path string) bool {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	if attrs, err := windows.GetFileAttributes(name); err == nil && attrs&windows.FILE_ATTRIBUTE_READONLY != 0 {
		return true
	}
	h, err := windows.CreateFile(name, windows.DELETE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	marked := byte(1)
	if windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &marked, 1) != nil {
		return false
	}
	cleared := byte(0)
	_ = windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &cleared, 1)
	return true
}

// keepBackups takes the backups lock, under which every look at the backup binaries beside program and every change to them runs. A
// look marks a backup for deletion for a moment (removable), and a look that cleared its mark while another process deleted the same
// backup would cancel that deletion. The lock lives in the installation's cache folder, so every process that runs this installation
// shares it, and its holders keep it for moments, so the wait blocks until it is free.
func keepBackups(ctx context.Context, program string) (func(), error) {
	return fsx.AwaitLock(ctx, filepath.Join(Cache(), "installs", IDOf(program), "backups.lock"))
}

// move atomically renames from to to with MOVEFILE_WRITE_THROUGH.
func move(from, to string) error {
	src, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	dst, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(src, dst, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH); err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}
