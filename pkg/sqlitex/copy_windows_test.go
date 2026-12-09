//go:build windows

package sqlitex

import (
	"os"
	"path/filepath"
	"testing"
)

// Windows refuses to replace a database a connection of this process holds, which the replace relies on in place of a listing of the
// files this process has open, and the header of the held database still reads through a handle of its own
func TestHeldHereLeavesTheRefusalToWindows(t *testing.T) {
	dir := t.TempDir()
	path, staged := filepath.Join(dir, "state.db"), filepath.Join(dir, "staged.db")
	copyDatabase(t, path, "delete", 1)
	conn, release := walConnect(t, path, "_pragma=busy_timeout(0)")
	defer release()
	if got := walCount(t, conn); got != 1 {
		t.Fatalf("the database holds %d rows", got)
	}
	if held, known := heldHere(path); held || !known {
		t.Fatalf("heldHere answered held %v, known %v", held, known)
	}
	writeFiles(t, map[string]string{staged: "a copy"})
	if err := os.Rename(staged, path); err == nil {
		t.Fatal("Windows replaced a database a connection of this process holds")
	}
	if head, ok := headerOf(path, len(headerMagic)); !ok || string(head) != headerMagic {
		t.Fatalf("the header of the held database reads %q, %v", head, ok)
	}
}
