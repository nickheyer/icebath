//go:build windows

package fsx

import (
	"errors"
	"io/fs"
	"math"
	"os"
	"runtime"
	"strconv"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Exit code GetExitCodeProcess reports for a process still running
const stillActive = 259

// Windows follows no planted link when opening a lock file
const noFollow = 0

// lockSys keeps a lock wait's Overlapped inside the wait, which lives on the heap.
// Windows writes into it after LockFileEx returned, so it must not sit on a stack that the Go runtime moves.
type lockSys struct {
	overlapped windows.Overlapped
}

// lockCall runs one lock call on ol, and waits for Windows to finish it when it is left pending.
// Windows writes into ol until then, so ol must sit on the heap.
func lockCall(f *os.File, ol *windows.Overlapped, call func(windows.Handle, *windows.Overlapped) error) error {
	h := windows.Handle(f.Fd())
	err := call(h, ol)
	if errors.Is(err, windows.ERROR_IO_PENDING) {
		var done uint32
		err = windows.GetOverlappedResult(h, ol, &done, true)
	}
	return err
}

// heapOverlapped returns a new Overlapped pinned on the heap, and the function that unpins it.
func heapOverlapped() (*windows.Overlapped, func()) {
	pin := new(runtime.Pinner)
	ol := new(windows.Overlapped)
	pin.Pin(ol)
	return ol, pin.Unpin
}

// One attempt at the exclusive lock of the first byte without waiting, false and no error when another handle holds it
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

// waitLock locks the first byte of the wait's file exclusively, blocked while another handle holds it.
func waitLock(w *lockWait) error {
	err := lockCall(w.f, &w.sys.overlapped, func(h windows.Handle, ol *windows.Overlapped) error {
		return windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, ol)
	})
	if err != nil {
		return &fs.PathError{Op: "lock", Path: w.f.Name(), Err: err}
	}
	return nil
}

// Releases the lock f holds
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

// What Windows tells of a file through a handle as FILE_STANDARD_INFO lays it out
type standardInfo struct {
	AllocationSize int64
	EndOfFile      int64
	NumberOfLinks  uint32
	DeletePending  bool
	Directory      bool
}

// Whether the file whose lock f holds still has a name, asked of the file and not of its name: Windows tells through the handle how
// many names the file has left and whether it goes with its last handle. The lock is not asked for again, as Windows gives no lock
// twice to one handle
func Linked(f *os.File) bool {
	var info standardInfo
	err := windows.GetFileInformationByHandleEx(windows.Handle(f.Fd()), windows.FileStandardInfo, (*byte)(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)))
	return err == nil && !info.DeletePending && info.NumberOfLinks > 0
}

// Whether no process with the pid is running, one this process may not open still counting as alive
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

// Whether a failure is another program, usually an antivirus scan, holding the file for a while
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

// Whether the path is a regular file, which Windows runs whatever its bits
func Executable(path string) bool { return IsFile(path) }

// Bytes this user may still store on the volume of the path and the size of the volume. false when the volume tells nothing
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

// Windows flushes a rename with the file
func syncDir(string) {}

// Version of the file or folder at path from one look through a handle, empty when it is missing: its time of last write and size, and its
// volume and file index, which a file put in its place does not share. Its creation time cannot tell that, as Windows gives a file made or
// renamed under a name just let go the creation time of the one that had it. The handle asks for no access and shares all, as
// os.SameFile's does. And the later of its times of last write and creation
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
