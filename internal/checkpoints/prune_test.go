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

// TestPruneDeletesAGoneFolderOnlyWhenConfirmed saves checkpoints for two projects and deletes the folder of one, then checks that a
// prune keeps that project and lists it as missing, that a dry run confirming it deletes nothing but reports it, and that a prune
// confirming it deletes that project alone.
func TestPruneDeletesAGoneFolderOnlyWhenConfirmed(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "kept")
	checkpoint(t, s, wd, "kept project")
	other := filepath.Join(filepath.Dir(wd), "other")
	put(t, filepath.Join(other, "b.txt"), "gone")
	checkpoint(t, s, other, "gone project")
	if err := os.RemoveAll(other); err != nil {
		t.Fatal(err)
	}
	projects := func() map[string]bool {
		t.Helper()
		out := map[string]bool{}
		for _, project := range s.Status(t.Context()).Projects {
			out[project.Hash] = project.Exists
		}
		return out
	}
	hash := ""
	for found, exists := range projects() {
		if !exists {
			hash = found
		}
	}
	if hash == "" {
		t.Fatal("Status lists no project whose folder is gone")
	}
	pruned, err := s.Prune(PruneOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if pruned.Orphans != 0 || len(pruned.Missing) != 1 || pruned.Missing[0].Hash != hash || len(projects()) != 2 {
		t.Fatalf("Prune() = %+v, want the project whose folder is gone kept and listed as missing", pruned)
	}
	planned, err := s.Prune(PruneOptions{Confirmed: map[string]bool{hash: true}, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if planned.Orphans != 1 || len(planned.Deleted) != 1 || planned.Deleted[0].Hash != hash || len(projects()) != 2 {
		t.Fatalf("Prune(dry run) = %+v, want the confirmed project reported and nothing deleted", planned)
	}
	done, err := s.Prune(PruneOptions{Confirmed: map[string]bool{hash: true}})
	if err != nil {
		t.Fatal(err)
	}
	left := projects()
	if done.Orphans != 1 || len(done.Missing) != 0 || len(left) != 1 || left[hash] {
		t.Fatalf("Prune(confirmed) = %+v leaving %v, want the confirmed project deleted and the other kept", done, left)
	}
	for _, exists := range left {
		if !exists {
			t.Errorf("Prune(confirmed) kept a project whose folder is gone: %v", left)
		}
	}
}
