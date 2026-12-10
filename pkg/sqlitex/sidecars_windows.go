//go:build windows

package sqlitex

import (
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
)

// sidecarMoreData is Win32 ERROR_MORE_DATA returned by RmGetList when the buffer is too small.
const sidecarMoreData = 234

// sidecarListTries caps Restart Manager list retries when the process count grows between calls.
const sidecarListTries = 4

// Windows Restart Manager API entry points.
var (
	sidecarManager  = windows.NewLazySystemDLL("rstrtmgr.dll")
	sidecarStart    = sidecarManager.NewProc("RmStartSession")
	sidecarRegister = sidecarManager.NewProc("RmRegisterResources")
	sidecarList     = sidecarManager.NewProc("RmGetList")
	sidecarEnd      = sidecarManager.NewProc("RmEndSession")
)

// sidecarProcess mirrors Win32 RM_PROCESS_INFO.
type sidecarProcess struct {
	PID         uint32
	Started     windows.Filetime
	App         [256]uint16
	Service     [64]uint16
	Type        uint32
	Status      uint32
	Session     uint32
	Restartable int32
}

// sidecarIdentity returns the volume serial and file index for path using a zero-access fully shared handle.
func sidecarIdentity(path string) (Identity, bool) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return Identity{}, false
	}
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	h, err := windows.CreateFile(name, 0, share, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return Identity{}, false
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &info) != nil {
		return Identity{}, false
	}
	return Identity{Dev: uint64(info.VolumeSerialNumber), Ino: uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)}, true
}

// sidecarScan returns empty on Windows because SQLite opens files without FILE_SHARE_DELETE, preventing unlinked WAL generations.
func sidecarScan(string, bool) ([]SidecarHolder, error) {
	return nil, nil
}

// sidecarCount queries Windows Restart Manager for the number of distinct processes holding path open.
func sidecarCount(path string) (int, bool) {
	for _, proc := range []*windows.LazyProc{sidecarStart, sidecarRegister, sidecarList, sidecarEnd} {
		if proc.Find() != nil {
			return 0, false
		}
	}
	name, err := windows.UTF16PtrFromString(sidecarResolved(path))
	if err != nil {
		return 0, false
	}
	var session uint32
	// Session key buffer is CCH_RM_SESSION_KEY + 1 UTF-16 code units.
	key := make([]uint16, 33)
	if r, _, _ := sidecarStart.Call(uintptr(unsafe.Pointer(&session)), 0, uintptr(unsafe.Pointer(&key[0]))); r != 0 {
		return 0, false
	}
	defer sidecarEnd.Call(uintptr(session))
	names := []*uint16{name}
	if r, _, _ := sidecarRegister.Call(uintptr(session), 1, uintptr(unsafe.Pointer(&names[0])), 0, 0, 0, 0); r != 0 {
		return 0, false
	}
	list := make([]sidecarProcess, 8)
	for range sidecarListTries {
		var needed, reasons uint32
		have := uint32(len(list))
		r, _, _ := sidecarList.Call(uintptr(session), uintptr(unsafe.Pointer(&needed)), uintptr(unsafe.Pointer(&have)),
			uintptr(unsafe.Pointer(&list[0])), uintptr(unsafe.Pointer(&reasons)))
		switch r {
		case 0:
			pids := map[uint32]bool{}
			for _, process := range list[:min(int(have), len(list))] {
				pids[process.PID] = true
			}
			return len(pids), true
		case sidecarMoreData:
			list = make([]sidecarProcess, max(int(needed), len(list))+1)
			continue
		}
		return 0, false
	}
	return 0, false
}

// sidecarStat returns the volume serial, file index, and size for handle fd (passed as int).
func sidecarStat(fd int) (Identity, int64, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(fd), &info); err != nil {
		return Identity{}, 0, err
	}
	id := Identity{Dev: uint64(info.VolumeSerialNumber), Ino: uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)}
	return id, int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow), nil
}

// sidecarRead performs a positioned read at off via Overlapped on handle fd without modifying the handle's file pointer or closing fd.
func sidecarRead(fd int, p []byte, off int64) (int, error) {
	var n uint32
	err := windows.ReadFile(windows.Handle(fd), p, &n, guardOverlapped(off))
	if errors.Is(err, windows.ERROR_HANDLE_EOF) {
		return 0, nil
	}
	return int(n), err
}
