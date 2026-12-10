//go:build windows

package sqlitex

import "os"

// create creates a private writable file at path, failing if an entry or symlink already exists.
func create(path string) error {
	made, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	return made.Close()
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
