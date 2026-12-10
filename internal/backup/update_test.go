package backup

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// emergencyDamaged creates a SQLite database with a corrupt leaf page in the second half of the file.
func emergencyDamaged(t *testing.T, path string) {
	t.Helper()
	run(t, path, `CREATE TABLE kept (word TEXT)`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 3000) INSERT INTO kept SELECT hex(zeroblob(500)) FROM n`)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Page size is stored at header bytes 16..18 (value 1 represents 65536).
	size := int(binary.BigEndian.Uint16(data[16:18]))
	if size == 1 {
		size = 1 << 16
	}
	for at := len(data) / size / 2; at < len(data)/size; at++ {
		page := data[at*size : (at+1)*size]
		// Page type 13 indicates a table B-tree leaf page.
		if page[0] != 13 {
			continue
		}
		for i := 8; i < 64; i++ {
			page[i] = 0xff
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatalf("no table leaf page found in second half of %s", path)
}

// Verify emergencyCopy fails on non-database files, cleans up staging files, and preserves prior emergency copies.
func TestEmergencyCopyOfAZeroedFileKeepsTheEarlierCopies(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	if err := os.WriteFile(path, make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	earlier := "state.db" + emergencyInfix + "2026-01-01T00-00-00-000000Z-1.bak"
	if err := os.WriteFile(filepath.Join(dir, earlier), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if made, _, err := emergencyCopy(t.Context(), path); err == nil {
		t.Fatalf("expected error for zeroed file, got %s", made)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if want := []string{"state.db", earlier}; !slices.Equal(names, want) {
		t.Fatalf("directory contents = %v, want %v", names, want)
	}
}

// Verify emergencyQuickCheck detects corrupt pages and passes healthy databases.
func TestEmergencyQuickCheckFindsADamagedPage(t *testing.T) {
	dir := t.TempDir()
	whole, damaged := filepath.Join(dir, "whole.db"), filepath.Join(dir, "damaged.db")
	run(t, whole, `CREATE TABLE kept (word TEXT)`, `INSERT INTO kept VALUES ('one')`)
	emergencyDamaged(t, damaged)
	if err := emergencyQuickCheck(t.Context(), whole); err != nil {
		t.Fatalf("quick check failed on valid database: %v", err)
	}
	if err := emergencyQuickCheck(t.Context(), damaged); err == nil {
		t.Fatal("expected quick check to fail on corrupt database")
	}
}
