//go:build windows

package sqlitex

import (
	"os"

	"golang.org/x/sys/windows"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// openNew creates a new private writable file at path without traversing reparse points, failing if an entry or symlink already exists.
func openNew(path string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.CREATE_NEW,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(h), path)
	if err := fsx.TightenFile(path); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return nil, err
	}
	return f, nil
}

// create creates a private writable file at path, failing if an entry or symlink already exists.
func create(path string) error {
	made, err := openNew(path)
	if err != nil {
		return err
	}
	if err := made.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// headerOf reads up to n bytes from path; Windows locks are per-handle, so opening a temporary handle preserves SQLite locks.
func headerOf(path string, n int) ([]byte, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	return readOnce(path, 0, n)
}

// heldHere always returns (false, true) on Windows because SQLite opens files without FILE_SHARE_DELETE, blocking conflicting replacements at the OS level.
func heldHere(string) (held, known bool) {
	return false, true
}
