//go:build unix

package checkpoints

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// locked makes path a file nobody can read until the test ends, and skips the test for a user no file mode stops.
func locked(t *testing.T, path, text string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("the superuser reads every file")
	}
	put(t, path, text)
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(path, 0o644) })
}

// TestSnapshotAndRestoreGoOnPastAFileGitCannotRead adds a file nobody can read to a project and checks that a snapshot is still
// taken, naming the file as left out, and that a restore of the project still restores the other files and leaves that one in place.
func TestSnapshotAndRestoreGoOnPastAFileGitCannotRead(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "checkpoint")
	first := checkpoint(t, s, wd, "a.txt alone")
	put(t, filepath.Join(wd, "a.txt"), "edited")
	locked(t, filepath.Join(wd, "locked.txt"), "left by another user")
	second := s.Take(t.Context(), wd, "with a file nobody can read")
	if second == "" || second == first {
		t.Fatalf("Take = %q with a file git cannot read in the project, want a new checkpoint", second)
	}
	if left := s.unheld(wd, second); !slices.Equal(left, []string{"locked.txt"}) {
		t.Fatalf("the checkpoint names %q as left out, want locked.txt", left)
	}
	restored, err := s.Restore(wd, first, "", false)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	holding(t, filepath.Join(wd, "a.txt"), "checkpoint")
	if _, err := os.Lstat(filepath.Join(wd, "locked.txt")); err != nil {
		t.Fatalf("locked.txt is gone after the restore: %v", err)
	}
	if restored.Safety == "" || len(restored.Deleted) != 0 {
		t.Fatalf("Safety = %q, Deleted = %q, want a restore that changed a.txt and removed nothing", restored.Safety, restored.Deleted)
	}
}

// TestRestoreNeverOverwritesAFileItCouldNotSave changes a checkpointed file and makes it unreadable, so the safety snapshot cannot
// save its content, and checks that restoring over it is refused by name and leaves the file as it is.
func TestRestoreNeverOverwritesAFileItCouldNotSave(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "checkpoint")
	put(t, filepath.Join(wd, "b.txt"), "one")
	sha := checkpoint(t, s, wd, "both files")
	put(t, filepath.Join(wd, "a.txt"), "edited")
	locked(t, filepath.Join(wd, "b.txt"), "a longer second version")
	_, err := s.Restore(wd, sha, "", false)
	if err == nil || !strings.Contains(err.Error(), "b.txt") || !strings.Contains(err.Error(), "not saved in any checkpoint") {
		t.Fatalf("Restore = %v, want a refusal naming b.txt as not saved in any checkpoint", err)
	}
	holding(t, filepath.Join(wd, "a.txt"), "edited")
	if err := os.Chmod(filepath.Join(wd, "b.txt"), 0o644); err != nil {
		t.Fatal(err)
	}
	holding(t, filepath.Join(wd, "b.txt"), "a longer second version")
}

// TestSafeRestoreRefusesWhenItCannotStageTheFiles keeps the checkpoints in a folder of the project, makes the store unwritable so
// the files cannot be staged for comparison, and checks that a safe restore reports that it could not tell what changed instead of
// comparing a stale index and answering that the files already match.
func TestSafeRestoreRefusesWhenItCannotStageTheFiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("the superuser writes to every folder")
	}
	_, wd := fresh(t)
	s := &Store{base: filepath.Join(wd, ".checkpoints"), enabled: true, snapshots: 50, timeout: time.Minute}
	put(t, filepath.Join(wd, "a.txt"), "checkpoint")
	sha := checkpoint(t, s, wd, "a.txt alone")
	put(t, filepath.Join(wd, "a.txt"), "written by the agent")
	s.Record(filepath.Join(wd, "a.txt"))
	if err := os.Chmod(s.store(), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(s.store(), 0o700) })
	restored, err := s.Restore(wd, sha, "", true)
	if err == nil || !strings.Contains(err.Error(), "Could not determine which files changed") {
		t.Fatalf("Restore = %+v, %v; want a refusal saying changed files could not be determined", restored, err)
	}
	holding(t, filepath.Join(wd, "a.txt"), "written by the agent")
	if _, err := s.Diff(t.Context(), wd, sha); err == nil || !strings.Contains(err.Error(), "Could not read the files") {
		t.Fatalf("Diff = %v, want an error saying files could not be read", err)
	}
}
