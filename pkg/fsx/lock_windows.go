//go:build windows

package fsx

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// lifeOf reports what Windows says about the process with the pid: whether it ended, and its creation time in the 100-nanosecond units
// that Windows counts from 1601. When this process may not wait on that process, the exit code decides, and a process that exited with
// the code Windows reports for a running process then counts as running
func lifeOf(pid int) (ended bool, start int64, known bool) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	waits := err == nil
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		h, err = windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	}
	if err != nil {
		return errors.Is(err, windows.ERROR_INVALID_PARAMETER), 0, false
	}
	defer windows.CloseHandle(h)
	if waits {
		if event, err := windows.WaitForSingleObject(h, 0); err == nil && event == windows.WAIT_OBJECT_0 {
			return true, 0, false
		}
	} else {
		var code uint32
		if windows.GetExitCodeProcess(h, &code) == nil && code != stillActive {
			return true, 0, false
		}
	}
	var created, exited, kernel, user windows.Filetime
	if windows.GetProcessTimes(h, &created, &exited, &kernel, &user) != nil {
		return false, 0, false
	}
	return false, int64(created.HighDateTime)<<32 | int64(created.LowDateTime), true
}

// namespace returns where this process's pids are unique on Windows, which has no pid namespaces: the computer, by the id that
// Windows keeps for it in the registry. The id is empty when the registry cannot be read. The second result is true because the
// computer id is always there to read
func namespace() (string, bool) {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Cryptography`, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return "", true
	}
	defer key.Close()
	id, _, err := key.GetStringValue("MachineGuid")
	if err != nil {
		return "", true
	}
	return id, true
}

// openRecord opens the lock file at path for a recorded lock, made with its folder when missing. Every handle shares the file for
// deletion, so a process that finds the holder dead can move the file away while a handle that a child inherited keeps it open
func openRecord(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return nil, err
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

// discard removes the name at path after a dead holder's lock file. Windows frees the name of an open file only through a rename, so the
// file moves to a new name in the same folder first. The delete after the rename completes when the inherited handle closes
func discard(path string) error {
	var tag [8]byte
	rand.Read(tag[:])
	aside := path + "." + hex.EncodeToString(tag[:]) + ".broken"
	if err := os.Rename(path, aside); err != nil {
		return err
	}
	return os.Remove(aside)
}
