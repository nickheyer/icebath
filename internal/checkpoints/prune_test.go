package checkpoints

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestMarksLeaveNothingInTheStore marks and records three commands that each rewrite 600 KB of fresh random data, and checks that the
// store stays within a few KB of its size before them and that no mark folder is left.
func TestMarksLeaveNothingInTheStore(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "one")
	checkpoint(t, s, wd, "first")
	before := size(s.store())
	data := make([]byte, 600<<10)
	for range 3 {
		rand.Read(data)
		if err := os.WriteFile(filepath.Join(wd, "data.bin"), data, 0o644); err != nil {
			t.Fatal(err)
		}
		baseline := s.Mark(t.Context(), wd)
		if baseline.Tree == "" {
			t.Fatal("Mark returned no tree")
		}
		rand.Read(data)
		if err := os.WriteFile(filepath.Join(wd, "data.bin"), data, 0o644); err != nil {
			t.Fatal(err)
		}
		s.RecordSince(wd, baseline)
	}
	if grown := size(s.store()) - before; grown > 16<<10 {
		t.Fatalf("the store grew by %d bytes over three marks, want no more than its ledger", grown)
	}
	marksLeft(t, s, 0)
}

// packs returns the names in the store's pack folder.
func packs(t *testing.T, s *Store) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(s.store(), "objects", "pack"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// TestTrimWithNothingPendingCollectsNoGarbage takes a snapshot into a store over its limit with no rewrite or taken-back restore
// pending, and checks that the snapshot dropped the oldest checkpoint without running a garbage collection, which would have packed the
// store's objects.
func TestTrimWithNothingPendingCollectsNoGarbage(t *testing.T) {
	s, wd := fresh(t)
	data := make([]byte, 600<<10)
	for _, name := range []string{"a.bin", "b.bin"} {
		rand.Read(data)
		if err := os.WriteFile(filepath.Join(wd, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	oldest := checkpoint(t, s, wd, "first")
	put(t, filepath.Join(wd, "a.txt"), "two")
	checkpoint(t, s, wd, "second")
	s.totalMB = 1
	if s.pending() {
		t.Fatal("a garbage collection is pending before the test")
	}
	listed := packs(t, s)
	put(t, filepath.Join(wd, "a.txt"), "three")
	checkpoint(t, s, wd, "third")
	if after := packs(t, s); !slices.Equal(after, listed) {
		t.Fatalf("pack files after the snapshot = %q, want %q as before", after, listed)
	}
	if kept := s.Snapshots(t.Context(), wd); slices.Contains(kept, oldest) {
		t.Fatalf("checkpoints = %q, want the oldest %s dropped to bring the store toward its limit", kept, oldest)
	}
}
