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

// lifeOf checks whether pid has exited and returns its creation time in 100-nanosecond intervals since 1601.
// If SYNCHRONIZE access is denied, it falls back to GetExitCodeProcess (treating STILL_ACTIVE as running).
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

// namespace returns the Windows MachineGuid from the registry to scope PID uniqueness to this host.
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

// openRecord opens path with FILE_SHARE_DELETE so dead-holder lock files can be renamed away while held by inherited descriptors.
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
	f := os.NewFile(uintptr(h), path)
	if err := tighten(f, path); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// discard renames path to a temporary name before deleting it so path is freed immediately while open handles remain.
func discard(path string) error {
	var tag [8]byte
	rand.Read(tag[:])
	aside := path + "." + hex.EncodeToString(tag[:]) + ".broken"
	if err := os.Rename(path, aside); err != nil {
		return err
	}
	return os.Remove(aside)
}
