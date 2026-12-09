//go:build windows

package sqlitex

import "os"

// create makes the file at path that a copy is written into. Windows refuses to create a file over any entry at the name, a link
// included, so a copy never writes through a link planted at its name and never removes a file it did not make. The mode leaves the file
// writable
func create(path string) error {
	made, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	return made.Close()
}

// headerOf reads the first n bytes of the file at path, fewer when the file is shorter, through a handle of its own. A Windows lock belongs
// to the handle that took it, so closing that handle releases none of the locks SQLite holds on the file. False when the file is not a
// regular file or can't be read
func headerOf(path string, n int) ([]byte, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	return readOnce(path, 0, n)
}

// heldHere reports whether this process holds the database at path in a way a replace must wait for. SQLite opens a database and its
// journals without delete sharing, so Windows itself refuses to remove or replace a file a connection of this process holds, and the
// replace stops at that refusal before the database changed. The answer is therefore never held, and always known
func heldHere(string) (held, known bool) {
	return false, true
}
