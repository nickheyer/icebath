//go:build windows

package fsx

import (
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// stillActive is the GetExitCodeProcess status code for a running Windows process.
const stillActive = 259

// lockSys stores an Overlapped struct on the heap inside lockWait because Windows writes to it asynchronously after LockFileEx returns.
type lockSys struct {
	overlapped windows.Overlapped
}

// lockCall invokes a LockFileEx or UnlockFileEx call on ol and waits if it completes asynchronously.
func lockCall(f *os.File, ol *windows.Overlapped, call func(windows.Handle, *windows.Overlapped) error) error {
	h := windows.Handle(f.Fd())
	err := call(h, ol)
	if errors.Is(err, windows.ERROR_IO_PENDING) {
		var done uint32
		err = windows.GetOverlappedResult(h, ol, &done, true)
	}
	return err
}

// heapOverlapped allocates and pins a heap Overlapped struct, returning it and its unpin callback.
func heapOverlapped() (*windows.Overlapped, func()) {
	pin := new(runtime.Pinner)
	ol := new(windows.Overlapped)
	pin.Pin(ol)
	return ol, pin.Unpin
}

// tryLock attempts a non-blocking exclusive lock on the first byte of f, returning false with nil error on contention.
func tryLock(f *os.File) (bool, error) {
	ol, unpin := heapOverlapped()
	defer unpin()
	err := lockCall(f, ol, func(h windows.Handle, ol *windows.Overlapped) error {
		return windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol)
	})
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, windows.ERROR_LOCK_VIOLATION), errors.Is(err, windows.ERROR_ACCESS_DENIED):
		return false, nil
	}
	return false, &fs.PathError{Op: "lock", Path: f.Name(), Err: err}
}

// waitLock acquires a blocking exclusive lock on the first byte of w.f.
func waitLock(w *lockWait) error {
	err := lockCall(w.f, &w.sys.overlapped, func(h windows.Handle, ol *windows.Overlapped) error {
		return windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, ol)
	})
	if err != nil {
		return &fs.PathError{Op: "lock", Path: w.f.Name(), Err: err}
	}
	return nil
}

// unlock releases the byte-range lock on f.
func unlock(f *os.File) error {
	ol, unpin := heapOverlapped()
	defer unpin()
	err := lockCall(f, ol, func(h windows.Handle, ol *windows.Overlapped) error {
		return windows.UnlockFileEx(h, 0, 1, 0, ol)
	})
	if err != nil {
		return &fs.PathError{Op: "unlock", Path: f.Name(), Err: err}
	}
	return nil
}

// standardInfo mirrors the Windows FILE_STANDARD_INFO layout.
type standardInfo struct {
	AllocationSize int64
	EndOfFile      int64
	NumberOfLinks  uint32
	DeletePending  bool
	Directory      bool
}

// Linked reports whether f still has at least one link and is not marked delete-pending.
func Linked(f *os.File) bool {
	var info standardInfo
	err := windows.GetFileInformationByHandleEx(windows.Handle(f.Fd()), windows.FileStandardInfo, (*byte)(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)))
	return err == nil && !info.DeletePending && info.NumberOfLinks > 0
}

// processGone reports whether no process exists for pid (inaccessible processes count as alive).
func processGone(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return errors.Is(err, windows.ERROR_INVALID_PARAMETER)
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code != stillActive
}

// Held reports whether err indicates transient file sharing or lock contention (such as antivirus scans).
func Held(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	switch errno {
	case windows.ERROR_ACCESS_DENIED, windows.ERROR_SHARING_VIOLATION, windows.ERROR_LOCK_VIOLATION, windows.ERROR_BUSY, syscall.EACCES, syscall.EPERM,
		syscall.EBUSY:
		return true
	}
	return false
}

// appExecLink is the reparse tag of a Windows App Execution Alias (IO_REPARSE_TAG_APPEXECLINK in winnt.h).
const appExecLink = 0x8000001B

// reparseTag returns the reparse tag of path itself without traversing it, or 0 when path is not a reparse point.
func reparseTag(path string) uint32 {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0
	}
	h, err := windows.CreateFile(name, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return 0
	}
	defer windows.CloseHandle(h)
	var info struct{ attributes, tag uint32 }
	if windows.GetFileInformationByHandleEx(h, windows.FileAttributeTagInfo, (*byte)(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info))) != nil || info.attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 {
		return 0
	}
	return info.tag
}

// appExecTarget reports whether path, following symlinks, resolves to a Windows App Execution Alias.
func appExecTarget(path string) bool {
	for range mostLinks {
		switch reparseTag(path) {
		case appExecLink:
			return true
		case windows.IO_REPARSE_TAG_SYMLINK:
			target, err := os.Readlink(path)
			if err != nil {
				return false
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(path), target)
			}
			path = target
		default:
			return false
		}
	}
	return false
}

// Executable reports whether path resolves to a regular file or a Windows App Execution Alias (which os.Stat reports as ModeIrregular).
func Executable(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return errors.Is(err, windows.ERROR_CANT_ACCESS_FILE) && appExecTarget(path)
	}
	if info.Mode().IsRegular() {
		return true
	}
	return !info.IsDir() && info.Mode()&fs.ModeIrregular != 0 && appExecTarget(path)
}

// Disk returns available user bytes and total volume size for path, or false if unavailable.
func Disk(path string) (free, total int64, ok bool) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, false
	}
	var available, size, all uint64
	if windows.GetDiskFreeSpaceEx(name, &available, &size, &all) != nil || size == 0 {
		return 0, 0, false
	}
	return int64(min(available, math.MaxInt64)), int64(min(size, math.MaxInt64)), true
}

// syncDir is a no-op on Windows because renames flush with the file.
func syncDir(string) {}

// version returns an identity stamp (last write time, size, volume serial, file index) and latest timestamp for path, or empty if missing.
// Creation time is excluded from the stamp because Windows file tunneling preserves creation times across delete/recreate cycles.
func version(path string) (string, time.Time) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", time.Time{}
	}
	h, err := windows.CreateFile(name, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", time.Time{}
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &info) != nil {
		return "", time.Time{}
	}
	written := info.LastWriteTime.Nanoseconds()
	stamp := strconv.FormatInt(written, 10) + ":" + strconv.FormatUint(uint64(info.FileSizeHigh)<<32|uint64(info.FileSizeLow), 10) + ":" +
		strconv.FormatUint(uint64(info.VolumeSerialNumber), 10) + ":" +
		strconv.FormatUint(uint64(info.FileIndexHigh)<<32|uint64(info.FileIndexLow), 10)
	return stamp, time.Unix(0, max(written, info.CreationTime.Nanoseconds()))
}

// identity returns the stamp version returns for path, which has no status change time to leave out, or empty if missing.
func identity(path string) string {
	stamp, _ := version(path)
	return stamp
}
