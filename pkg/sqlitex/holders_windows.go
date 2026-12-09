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

// The Restart Manager, which names every process that has a file open
var (
	foreignManager  = windows.NewLazySystemDLL("rstrtmgr.dll")
	foreignStart    = foreignManager.NewProc("RmStartSession")
	foreignRegister = foreignManager.NewProc("RmRegisterResources")
	foreignList     = foreignManager.NewProc("RmGetList")
	foreignEnd      = foreignManager.NewProc("RmEndSession")
)

const (
	// foreignKeyLength is the length of the session key RmStartSession writes, CCH_RM_SESSION_KEY and its ending NUL
	foreignKeyLength = 33
	// foreignTries is how many times the list is asked for again when the processes using the file changed between sizing the list and
	// reading it
	foreignTries = 4
	// foreignLineSize is the first size of the buffer that takes a command line, grown to what Windows asks for
	foreignLineSize = 1024
)

// foreignProcess is RM_UNIQUE_PROCESS: the process id and its start time
type foreignProcess struct {
	pid     uint32
	started windows.Filetime
}

// foreignInfo is RM_PROCESS_INFO, one process using a file, of which the scan reads the process id
type foreignInfo struct {
	process     foreignProcess
	app         [256]uint16
	service     [64]uint16
	kind        uint32
	status      uint32
	session     uint32
	restartable int32
}

// foreignScan is the scan Foreign runs on Windows, which asks the Restart Manager for the processes using each file of the database that
// exists, one session for each file, so every process comes with the file it holds. Windows refuses to remove a file a process has open,
// so no removed generation of a file can be held. Every process the manager names counts, and suspect has nothing to judge, as the
// manager answers for every process or fails as a whole. A failure ends the scan with an unsure entry
func foreignScan(path string, _ func(pid int) bool, stop *atomic.Bool) []Holder {
	var out []Holder
	for _, name := range foreignFamily(path) {
		if stop.Load() {
			return out
		}
		if _, err := os.Stat(name); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				out = append(out, Holder{Unsure: true, Target: fmt.Sprintf("the file %s can't be looked at: %v", name, err)})
			}
			continue
		}
		pids, err := foreignUsers(name)
		if err != nil {
			return append(out, Holder{Unsure: true, Target: fmt.Sprintf("the Windows Restart Manager could not name the processes using %s: %v",
				name, err)})
		}
		for _, pid := range pids {
			out = append(out, Holder{PID: pid, Target: name})
		}
	}
	return out
}

// foreignUsers returns the ids of the other processes using the file, through one Restart Manager session that always ends. The list is
// sized first, then read, and asked for again at most foreignTries times while the processes using the file keep changing in between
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
	return nil, errors.New("the set of processes using the file kept changing while the list was read")
}

// Argv returns the command line of the process, split the way Windows splits one into arguments, or the path of its program alone when
// Windows gives that and not the command line. Nil when the process can't be opened
func Argv(pid int) []string {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(h)
	size := uint32(foreignLineSize)
	for range foreignTries {
		// Whole 64-bit words, so the UNICODE_STRING at the start of the buffer is aligned for its pointer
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

// foreignImage returns the path of the program the open process runs as a command line of one word, nil when Windows does not give it
func foreignImage(h windows.Handle) []string {
	buf := make([]uint16, windows.MAX_LONG_PATH)
	size := uint32(len(buf))
	if windows.QueryFullProcessImageName(h, 0, &buf[0], &size) != nil || size == 0 {
		return nil
	}
	return []string{windows.UTF16ToString(buf[:size])}
}

// Environ returns nil: Windows gives the environment of another process only to a reader of its memory, and the scan never needs it here,
// as the Restart Manager judges every process itself
func Environ(int) map[string]string { return nil }

// WorkDir returns an empty folder: Windows gives the working folder of another process only to a reader of its memory, and the scan never
// needs it here
func WorkDir(int) string { return "" }

// WriteLocks reports false: Windows keeps no table of byte range locks that a process can read
func WriteLocks(string) ([]string, bool) { return nil, false }
