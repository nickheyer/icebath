package checkpoints

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// crowd fills dir with n empty files.
func crowd(t *testing.T, dir string, n int) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range n {
		if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestRestoreRefusesWhenItCannotSaveTheFilesFirst edits a file after a checkpoint and then gives the project more entries than a
// snapshot may hold, and checks that a full restore refuses with the reason, overwrites and removes nothing, and leaves the checkpoint
// list as it was.
func TestRestoreRefusesWhenItCannotSaveTheFilesFirst(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "checkpoint")
	sha := checkpoint(t, s, wd, "a.txt as checkpointed")
	put(t, filepath.Join(wd, "a.txt"), "edited")
	crowd(t, filepath.Join(wd, "data"), maxFiles+1)
	listed := s.Snapshots(t.Context(), wd)
	_, err := s.Restore(wd, sha, "", false)
	if err == nil || !strings.Contains(err.Error(), "Could not save a safety checkpoint for "+wd+" first, so nothing was restored.") {
		t.Fatalf("Restore err = %v, want a refusal saying no checkpoint could be saved first", err)
	}
	holding(t, filepath.Join(wd, "a.txt"), "edited")
	if _, err := os.Lstat(filepath.Join(wd, "data", strconv.Itoa(maxFiles))); err != nil {
		t.Fatalf("a file the restore should have left alone is gone: %v", err)
	}
	if after := s.Snapshots(t.Context(), wd); !slices.Equal(after, listed) {
		t.Fatalf("checkpoints after the refused restore = %q, want %q as before", after, listed)
	}
}

// TestSnapshotLeavesOutWhatExcludedFoldersHold gives a project more entries than a snapshot may hold, all inside node_modules, which
// every snapshot leaves out, and checks that the project is still checkpointed.
func TestSnapshotLeavesOutWhatExcludedFoldersHold(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "checkpoint")
	crowd(t, filepath.Join(wd, "node_modules", "dependency"), maxFiles+1)
	checkpoint(t, s, wd, "a project with its dependencies installed")
}

// TestRestoreNamesTheCheckpointHoldingTheFilesBefore restores a checkpoint over an edited file and a file made since, and checks that the
// restore names the newest checkpoint as the one holding the files as they were, reports the removed file, and that restoring that
// checkpoint brings both files back.
func TestRestoreNamesTheCheckpointHoldingTheFilesBefore(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "checkpoint")
	sha := checkpoint(t, s, wd, "a.txt as checkpointed")
	put(t, filepath.Join(wd, "a.txt"), "edited")
	put(t, filepath.Join(wd, "extra.txt"), "made later")
	restored, err := s.Restore(wd, sha, "", false)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	holding(t, filepath.Join(wd, "a.txt"), "checkpoint")
	if listed := s.Snapshots(t.Context(), wd); restored.Safety == "" || !strings.HasPrefix(listed[0], restored.Safety) {
		t.Fatalf("Safety = %q, want the newest checkpoint %q", restored.Safety, listed[0])
	}
	if !slices.Equal(restored.Deleted, []string{"extra.txt"}) {
		t.Fatalf("Deleted = %q, want [extra.txt]", restored.Deleted)
	}
	if restored.Reason != "a.txt as checkpointed" {
		t.Fatalf("Reason = %q, want the checkpoint's own reason", restored.Reason)
	}
	if _, err := s.Restore(wd, restored.Safety, "", false); err != nil {
		t.Fatalf("Restore(%s): %v", restored.Safety, err)
	}
	holding(t, filepath.Join(wd, "a.txt"), "edited")
	holding(t, filepath.Join(wd, "extra.txt"), "made later")
}

// TestRestoreIntoAFolderWithNothingToSaveCanBeUndone restores a checkpoint into a folder holding nothing a snapshot saves, and checks
// that the restore still names a checkpoint holding the folder as it was, which undoing the restore returns to.
func TestRestoreIntoAFolderWithNothingToSaveCanBeUndone(t *testing.T) {
	s, wd := fresh(t)
	other := filepath.Join(filepath.Dir(wd), "other")
	put(t, filepath.Join(other, "a.txt"), "other project")
	sha := checkpoint(t, s, other, "the other project")
	restored, err := s.Restore(wd, sha, "", false)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	holding(t, filepath.Join(wd, "a.txt"), "other project")
	if restored.Safety == "" {
		t.Fatal("Safety is empty, want the checkpoint of the folder as it was")
	}
	if _, err := s.Restore(wd, restored.Safety, "", false); err != nil {
		t.Fatalf("Restore(%s): %v", restored.Safety, err)
	}
	if _, err := os.Lstat(filepath.Join(wd, "a.txt")); err == nil {
		t.Fatal("a.txt is still there after undoing the restore")
	}
}

// TestFailedPutBackNamesARestoreThatUndoesIt checks that the error of a restore whose files could not all be put back names the safety
// checkpoint with a restore of everything it holds for a project restore, and of the one path for a file restore, never a safe restore,
// which would keep the files the failed restore changed.
func TestFailedPutBackNamesARestoreThatUndoesIt(t *testing.T) {
	safety := "0123456789abcdef0123456789abcdef01234567"
	whole := putBackFailed("Could not restore files: Git failed.", []string{"a.txt"}, safety, "")
	if !strings.Contains(whole, "Checkpoint 01234567 saved their state before this restore. Run /rollback 01234567 --all to restore it.") {
		t.Fatalf("putBackFailed = %q, want it to name /rollback 01234567 --all", whole)
	}
	one := putBackFailed("Could not restore files: Git failed.", []string{"src/a.txt"}, safety, "src")
	if !strings.Contains(one, "Run /rollback 01234567 src to restore it.") || strings.Contains(one, "--all") {
		t.Fatalf("putBackFailed = %q, want it to name /rollback 01234567 src alone", one)
	}
}

// TestSafeRestoreWithNothingToChangeTakesNoCheckpoint runs a safe restore after the agent's only change was undone by hand, and checks
// that it reports the checkpoint's own reason, names no safety checkpoint and leaves the checkpoint list as it was.
func TestSafeRestoreWithNothingToChangeTakesNoCheckpoint(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "checkpoint")
	sha := checkpoint(t, s, wd, "a.txt as checkpointed")
	put(t, filepath.Join(wd, "a.txt"), "agent")
	s.Record(filepath.Join(wd, "a.txt"))
	put(t, filepath.Join(wd, "a.txt"), "checkpoint")
	listed := s.Snapshots(t.Context(), wd)
	restored, err := s.Restore(wd, sha, "", true)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if !restored.Safe || restored.Safety != "" || len(restored.Files) != 0 || restored.Reason != "a.txt as checkpointed" {
		t.Fatalf("Safe = %v, Safety = %q, Files = %q, Reason = %q; want a safe restore that changed nothing, with the checkpoint's reason",
			restored.Safe, restored.Safety, restored.Files, restored.Reason)
	}
	if after := s.Snapshots(t.Context(), wd); !slices.Equal(after, listed) {
		t.Fatalf("checkpoints after a restore that changed nothing = %q, want %q as before", after, listed)
	}
}
