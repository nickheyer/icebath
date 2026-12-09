package backup

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// emergencyDamaged makes a database at path whose table has a leaf page in its second half damaged the way a torn write damages one: its
// cell pointers point past the end of the page
func emergencyDamaged(t *testing.T, path string) {
	t.Helper()
	run(t, path, `CREATE TABLE kept (word TEXT)`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 3000) INSERT INTO kept SELECT hex(zeroblob(500)) FROM n`)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// The page size is the two bytes at offset 16 of the header, where 1 stands for 65536
	size := int(binary.BigEndian.Uint16(data[16:18]))
	if size == 1 {
		size = 1 << 16
	}
	for at := len(data) / size / 2; at < len(data)/size; at++ {
		page := data[at*size : (at+1)*size]
		// A leaf page of a table starts with the type 13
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
	t.Fatalf("%s has no leaf page of a table in its second half", path)
}

// An emergency copy of a file that holds no database fails: it makes no copy, leaves no staging copy and keeps every earlier emergency
// copy (upstream test_preflight_backup_of_a_zeroed_file_raises_the_same)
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
		t.Fatalf("an emergency copy of a zeroed file was made at %s", made)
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
		t.Fatalf("the folder holds %v after the failed copy; want %v", names, want)
	}
}

// The quick check that an emergency copy larger than the limit of sqlitex.Check passes as well finds a damaged page, and passes a whole
// copy (upstream preflight_backup, PRAGMA quick_check on the staged copy)
func TestEmergencyQuickCheckFindsADamagedPage(t *testing.T) {
	dir := t.TempDir()
	whole, damaged := filepath.Join(dir, "whole.db"), filepath.Join(dir, "damaged.db")
	run(t, whole, `CREATE TABLE kept (word TEXT)`, `INSERT INTO kept VALUES ('one')`)
	emergencyDamaged(t, damaged)
	if err := emergencyQuickCheck(t.Context(), whole); err != nil {
		t.Fatalf("a whole copy failed the quick check: %v", err)
	}
	if err := emergencyQuickCheck(t.Context(), damaged); err == nil {
		t.Fatal("a copy with a damaged page passed the quick check")
	}
}
