//go:build windows

package sqlitex

import (
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
)

// sidecarMoreData is ERROR_MORE_DATA, which RmGetList returns when the process list it was given is too short
const sidecarMoreData = 234

// sidecarListTries is how many times sidecarCount asks Restart Manager for the list again after the list outgrew the space it gave
const sidecarListTries = 4

// The Restart Manager calls, which name every process that has a file open
var (
	sidecarManager  = windows.NewLazySystemDLL("rstrtmgr.dll")
	sidecarStart    = sidecarManager.NewProc("RmStartSession")
	sidecarRegister = sidecarManager.NewProc("RmRegisterResources")
	sidecarList     = sidecarManager.NewProc("RmGetList")
	sidecarEnd      = sidecarManager.NewProc("RmEndSession")
)

// sidecarProcess mirrors RM_PROCESS_INFO: the RM_UNIQUE_PROCESS pair of process id and start time, the application name of
// CCH_RM_MAX_APP_NAME+1 UTF-16 units, the service name of CCH_RM_MAX_SVC_NAME+1 units, then the application type, its status, its
// terminal session and whether it can restart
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

// sidecarIdentity returns the identity of the file at path, following links, through a handle that asks for no access and shares
// everything, so it refuses nothing SQLite or another process does with the file. False when the file can't be opened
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

// sidecarScan finds no holder on Windows. SQLite opens its files there without delete sharing, so Windows refuses to remove or rename a
// log file while SQLite holds it, and no generation of the log ever outlives its name
func sidecarScan(string, bool) ([]SidecarHolder, error) {
	return nil, nil
}

// sidecarCount asks Restart Manager which processes have the database file, its links followed, open, and counts them once each. It asks
// again with a longer list while the list keeps outgrowing the space given, sidecarListTries times at most. False when Restart Manager is
// missing or refuses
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
	// The session key is CCH_RM_SESSION_KEY+1 UTF-16 units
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

// sidecarStat returns the identity and the size of the file behind a handle of this process, passed as an int the way the guard passes
// handles
func sidecarStat(fd int) (Identity, int64, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(fd), &info); err != nil {
		return Identity{}, 0, err
	}
	id := Identity{Dev: uint64(info.VolumeSerialNumber), Ino: uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)}
	return id, int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow), nil
}

// sidecarRead reads into p from offset off of the file behind a handle of this process, passed as an int. The offset goes in the
// Overlapped, so the read never depends on where the handle's own file position is, and nothing here closes the handle
func sidecarRead(fd int, p []byte, off int64) (int, error) {
	var n uint32
	err := windows.ReadFile(windows.Handle(fd), p, &n, guardOverlapped(off))
	if errors.Is(err, windows.ERROR_HANDLE_EOF) {
		return 0, nil
	}
	return int(n), err
}
