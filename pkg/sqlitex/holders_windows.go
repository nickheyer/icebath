//go:build windows

package sqlitex

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows Restart Manager API entry points for enumerating processes locking a file.
var (
	foreignManager  = windows.NewLazySystemDLL("rstrtmgr.dll")
	foreignStart    = foreignManager.NewProc("RmStartSession")
	foreignRegister = foreignManager.NewProc("RmRegisterResources")
	foreignList     = foreignManager.NewProc("RmGetList")
	foreignEnd      = foreignManager.NewProc("RmEndSession")
)

const (
	// foreignKeyLength is CCH_RM_SESSION_KEY + 1 (33 UTF-16 code units).
	foreignKeyLength = 33
	// foreignTries caps retries when ERROR_MORE_DATA indicates the process list grew between calls.
	foreignTries = 4
	// foreignLineSize is the initial buffer size for reading a remote process command line.
	foreignLineSize = 1024
)

// foreignProcess mirrors Win32 RM_UNIQUE_PROCESS.
type foreignProcess struct {
	pid     uint32
	started windows.Filetime
}

// foreignInfo mirrors Win32 RM_PROCESS_INFO.
type foreignInfo struct {
	process     foreignProcess
	app         [256]uint16
	service     [64]uint16
	kind        uint32
	status      uint32
	session     uint32
	restartable int32
}

// foreignScan queries Windows Restart Manager for processes using path or its existing sidecars.
// Any stat or Restart Manager error returns an Unsure holder entry.
func foreignScan(path string, _ func(pid int) bool, stop *atomic.Bool) []Holder {
	var out []Holder
	for _, name := range foreignFamily(path) {
		if stop.Load() {
			return out
		}
		if _, err := os.Stat(name); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				out = append(out, Holder{Unsure: true, Target: fmt.Sprintf("cannot stat %s: %v", name, err)})
			}
			continue
		}
		pids, err := foreignUsers(name)
		if err != nil {
			return append(out, Holder{Unsure: true, Target: fmt.Sprintf("Windows Restart Manager failed for %s: %v",
				name, err)})
		}
		for _, pid := range pids {
			out = append(out, Holder{PID: pid, Target: name})
		}
	}
	return out
}

// foreignUsers returns distinct external PIDs holding name via a Restart Manager session.
func foreignUsers(name string) ([]int, error) {
	for _, proc := range []*windows.LazyProc{foreignStart, foreignRegister, foreignList, foreignEnd} {
		if err := proc.Find(); err != nil {
			return nil, err
		}
	}
	var session uint32
	var key [foreignKeyLength]uint16
	if rc, _, _ := foreignStart.Call(uintptr(unsafe.Pointer(&session)), 0, uintptr(unsafe.Pointer(&key[0]))); rc != 0 {
		return nil, fmt.Errorf("RmStartSession failed: %w", windows.Errno(rc))
	}
	defer foreignEnd.Call(uintptr(session))
	file, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	files := []*uint16{file}
	if rc, _, _ := foreignRegister.Call(uintptr(session), uintptr(len(files)), uintptr(unsafe.Pointer(&files[0])), 0, 0, 0, 0); rc != 0 {
		return nil, fmt.Errorf("RmRegisterResources failed: %w", windows.Errno(rc))
	}
	var apps []foreignInfo
	for range foreignTries {
		var needed, reasons uint32
		count := uint32(len(apps))
		var rc uintptr
		if len(apps) > 0 {
			rc, _, _ = foreignList.Call(uintptr(session), uintptr(unsafe.Pointer(&needed)), uintptr(unsafe.Pointer(&count)),
				uintptr(unsafe.Pointer(&apps[0])), uintptr(unsafe.Pointer(&reasons)))
		} else {
			rc, _, _ = foreignList.Call(uintptr(session), uintptr(unsafe.Pointer(&needed)), uintptr(unsafe.Pointer(&count)), 0,
				uintptr(unsafe.Pointer(&reasons)))
		}
		switch {
		case rc == 0:
			own := os.Getpid()
			var pids []int
			for _, app := range apps[:min(int(count), len(apps))] {
				if pid := int(app.process.pid); pid != own && !slices.Contains(pids, pid) {
					pids = append(pids, pid)
				}
			}
			return pids, nil
		case windows.Errno(rc) != windows.ERROR_MORE_DATA:
			return nil, fmt.Errorf("RmGetList failed: %w", windows.Errno(rc))
		}
		apps = make([]foreignInfo, needed)
	}
	return nil, errors.New("process list kept changing while querying Restart Manager")
}

// Argv returns the command-line arguments for pid (falling back to the executable path), or nil if the process cannot be opened.
func Argv(pid int) []string {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(h)
	size := uint32(foreignLineSize)
	for range foreignTries {
		// Allocate uint64 elements so the leading UNICODE_STRING is 8-byte aligned.
		buf := make([]uint64, (size+7)/8)
		var got uint32
		err := windows.NtQueryInformationProcess(h, windows.ProcessCommandLineInformation, unsafe.Pointer(&buf[0]), uint32(len(buf)*8), &got)
		switch {
		case err == nil:
			line := (*windows.NTUnicodeString)(unsafe.Pointer(&buf[0])).String()
			if argv, err := windows.DecomposeCommandLine(line); err == nil && len(argv) > 0 {
				return argv
			}
			return foreignImage(h)
		case errors.Is(err, windows.STATUS_INFO_LENGTH_MISMATCH), errors.Is(err, windows.STATUS_BUFFER_TOO_SMALL),
			errors.Is(err, windows.STATUS_BUFFER_OVERFLOW):
			size = max(got, size*2)
		default:
			return foreignImage(h)
		}
	}
	return foreignImage(h)
}

// foreignImage returns the executable path of handle h as a single-element slice, or nil on error.
func foreignImage(h windows.Handle) []string {
	buf := make([]uint16, windows.MAX_LONG_PATH)
	size := uint32(len(buf))
	if windows.QueryFullProcessImageName(h, 0, &buf[0], &size) != nil || size == 0 {
		return nil
	}
	return []string{windows.UTF16ToString(buf[:size])}
}

// Environ returns nil on Windows because Restart Manager identifies holders without reading remote process memory.
func Environ(int) map[string]string { return nil }

// WorkDir returns an empty string on Windows because Restart Manager identifies holders without reading remote process memory.
func WorkDir(int) string { return "" }

// WriteLocks returns false because Windows does not expose a readable system lock table.
func WriteLocks(string) ([]string, bool) { return nil, false }
