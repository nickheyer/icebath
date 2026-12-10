//go:build windows

package sqlitex

import (
	"os"
	"path/filepath"
	"testing"
)

// TestHeldHereLeavesTheRefusalToWindows verifies Windows blocks renaming over an open SQLite database while headerOf still reads it.
func TestHeldHereLeavesTheRefusalToWindows(t *testing.T) {
	dir := t.TempDir()
	path, staged := filepath.Join(dir, "state.db"), filepath.Join(dir, "staged.db")
	copyDatabase(t, path, "delete", 1)
	conn, release := walConnect(t, path, "_pragma=busy_timeout(0)")
	defer release()
	if got := walCount(t, conn); got != 1 {
		t.Fatalf("database row count = %d; expected 1", got)
	}
	if held, known := heldHere(path); held || !known {
		t.Fatalf("heldHere = (%v, %v); expected (false, true)", held, known)
	}
	writeFiles(t, map[string]string{staged: "a copy"})
	if err := os.Rename(staged, path); err == nil {
		t.Fatal("Windows replaced an open SQLite database")
	}
	if head, ok := headerOf(path, len(headerMagic)); !ok || string(head) != headerMagic {
		t.Fatalf("headerOf on open database = (%q, %v)", head, ok)
	}
}
