//go:build windows

package fsx

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	// fileDispositionDelete marks an open handle's file for deletion via FileDispositionInfoEx.
	fileDispositionDelete = 0x00000001
	// fileDispositionPOSIXSemantics unlinks the filename immediately on close even when other handles remain open.
	fileDispositionPOSIXSemantics = 0x00000002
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

// openRecord opens the lock file at path for recorded locking.
func openRecord(path string) (*os.File, error) { return openLock(path) }

// lockedNow reports whether a process holds the lock on f, from reading the byte that the lock covers, which takes nothing. A holder
// locks the lock file's first byte exclusively, and Windows refuses to read that byte through every other handle, in any process and
// over a network share alike. A read that ends at the end of the file finds a file its holder emptied on release. Any other refusal
// counts as held.
func lockedNow(f *os.File, _ string) bool {
	var first [1]byte
	_, err := f.ReadAt(first[:], 0)
	return err != nil && !errors.Is(err, io.EOF)
}

// discard renames path to a temporary name and deletes it with POSIX disposition semantics (falling back to os.Remove)
// so path is freed immediately even while open handles remain.
func discard(path string) error {
	var tag [8]byte
	_, _ = rand.Read(tag[:])
	aside := path + "." + hex.EncodeToString(tag[:]) + ".broken"
	if err := os.Rename(path, aside); err != nil {
		return err
	}
	_ = unlinkPOSIX(aside)
	return nil
}

// unlinkPOSIX opens path with DELETE access and removes it using FileDispositionInfoEx with POSIX semantics,
// falling back to os.Remove if opening or setting the disposition fails.
func unlinkPOSIX(path string) error {
	h, err := openEntry(path, windows.DELETE)
	if err != nil {
		return os.Remove(path)
	}
	flags := uint32(fileDispositionDelete | fileDispositionPOSIXSemantics)
	err = windows.SetFileInformationByHandle(h, windows.FileDispositionInfoEx, (*byte)(unsafe.Pointer(&flags)), uint32(unsafe.Sizeof(flags)))
	_ = windows.CloseHandle(h)
	if err != nil {
		return os.Remove(path)
	}
	return nil
}

// sweepBroken deletes leftover <lock>.<hex>.broken siblings from earlier discard calls once nothing holds them open.
func sweepBroken(path string) {
	dir := filepath.Dir(path)
	prefix, suffix := filepath.Base(path)+".", ".broken"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) {
			continue
		}
		tag := name[len(prefix) : len(name)-len(suffix)]
		if len(tag) == 0 {
			continue
		}
		if _, err := hex.DecodeString(tag); err != nil {
			continue
		}
		_ = os.Remove(filepath.Join(dir, name))
	}
}
