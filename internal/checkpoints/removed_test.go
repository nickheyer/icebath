package checkpoints

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// vanished fails the test unless nothing is at path.
func vanished(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err == nil {
		t.Fatalf("%s is still there", path)
	}
}

// noted returns the newest restore record the store wrote for other sessions.
func noted(t *testing.T, s *Store) Restore {
	t.Helper()
	kept, err := fsx.ReadJSON[[]Restore](filepath.Join(s.settings, restoresFile))
	if err != nil || len(kept) == 0 {
		t.Fatalf("no restore was recorded for other sessions: %v", err)
	}
	return kept[len(kept)-1]
}

// TestFullRestoreReportsWhatItRemoved restores the whole project over a file made since the checkpoint, and checks that the result and
// the record other sessions read both name the removed file.
func TestFullRestoreReportsWhatItRemoved(t *testing.T) {
	s, wd := fresh(t)
	s.settings = t.TempDir()
	put(t, filepath.Join(wd, "a.txt"), "checkpoint")
	sha := checkpoint(t, s, wd, "a.txt alone")
	put(t, filepath.Join(wd, "sub", "extra.txt"), "made later")
	restored, err := s.Restore(wd, sha, "", false)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	vanished(t, filepath.Join(wd, "sub", "extra.txt"))
	if !slices.Equal(restored.Deleted, []string{"sub/extra.txt"}) {
		t.Fatalf("Deleted = %q, want [sub/extra.txt]", restored.Deleted)
	}
	if note := noted(t, s); !slices.Equal(note.Deleted, []string{"sub/extra.txt"}) || note.File != "" || len(note.Files) != 0 {
		t.Fatalf("restore record = %+v, want a whole-project restore naming sub/extra.txt as removed", note)
	}
}

// TestFolderRestoreRemovesWhatTheCheckpointLacksThere restores one folder over files made since the checkpoint inside and outside it,
// and checks that only the file inside the folder is removed and reported, and that the file outside it is kept.
func TestFolderRestoreRemovesWhatTheCheckpointLacksThere(t *testing.T) {
	s, wd := fresh(t)
	s.settings = t.TempDir()
	put(t, filepath.Join(wd, "src", "a.txt"), "checkpoint")
	sha := checkpoint(t, s, wd, "src/a.txt alone")
	put(t, filepath.Join(wd, "src", "a.txt"), "edited")
	put(t, filepath.Join(wd, "src", "deep", "new.txt"), "made later")
	put(t, filepath.Join(wd, "top.txt"), "made later")
	restored, err := s.Restore(wd, sha, "src", false)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	holding(t, filepath.Join(wd, "src", "a.txt"), "checkpoint")
	vanished(t, filepath.Join(wd, "src", "deep"))
	holding(t, filepath.Join(wd, "top.txt"), "made later")
	if !slices.Equal(restored.Deleted, []string{"src/deep/new.txt"}) || restored.Safety == "" {
		t.Fatalf("Deleted = %q, Safety = %q, want src/deep/new.txt removed and a checkpoint to undo to", restored.Deleted, restored.Safety)
	}
	if note := noted(t, s); note.File != "src" || !slices.Equal(note.Deleted, []string{"src/deep/new.txt"}) {
		t.Fatalf("restore record = %+v, want src restored with src/deep/new.txt removed", note)
	}
}

// TestFileRestoreRemovesAFileTheCheckpointLacks restores one file the checkpoint does not hold, and checks that it is removed and
// reported.
func TestFileRestoreRemovesAFileTheCheckpointLacks(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "checkpoint")
	sha := checkpoint(t, s, wd, "a.txt alone")
	put(t, filepath.Join(wd, "new.txt"), "made later")
	restored, err := s.Restore(wd, sha, "new.txt", false)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	vanished(t, filepath.Join(wd, "new.txt"))
	if !slices.Equal(restored.Deleted, []string{"new.txt"}) {
		t.Fatalf("Deleted = %q, want [new.txt]", restored.Deleted)
	}
}

// TestSafeRestoreReportsWhatItRemoved lets the agent write a file the checkpoint lacks, and checks that a safe restore removes it and
// lists it both as removed and among the paths it changed.
func TestSafeRestoreReportsWhatItRemoved(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "checkpoint")
	sha := checkpoint(t, s, wd, "a.txt alone")
	put(t, filepath.Join(wd, "made.txt"), "agent")
	s.Record(filepath.Join(wd, "made.txt"))
	restored, err := s.Restore(wd, sha, "", true)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if !restored.Safe {
		t.Fatal("Restore ran without the agent write ledger, want a safe restore")
	}
	vanished(t, filepath.Join(wd, "made.txt"))
	if !slices.Equal(restored.Deleted, []string{"made.txt"}) || !slices.Equal(restored.Files, []string{"made.txt"}) {
		t.Fatalf("Deleted = %q, Files = %q, want made.txt in both", restored.Deleted, restored.Files)
	}
}
