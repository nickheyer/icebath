package checkpoints

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// leftOutProject makes a project whose checkpoint could not hold data/big.bin, which was over the size limit then, cuts the file down to a
// few bytes and edits a file the checkpoint holds beside it. It returns the store, the project and the checkpoint.
func leftOutProject(t *testing.T) (*Store, string, string) {
	t.Helper()
	s, wd := fresh(t)
	s.fileMB = 1
	put(t, filepath.Join(wd, "data", "big.bin"), string(bytes.Repeat([]byte("x"), 2<<20)))
	put(t, filepath.Join(wd, "data", "keep.txt"), "checkpoint")
	sha := checkpoint(t, s, wd, "big.bin is too large")
	if left := s.unheld(wd, sha); !slices.Equal(left, []string{"data/big.bin"}) {
		t.Fatalf("the checkpoint names %q as left out, want data/big.bin", left)
	}
	put(t, filepath.Join(wd, "data", "big.bin"), "small")
	put(t, filepath.Join(wd, "data", "keep.txt"), "edited")
	return s, wd, sha
}

// TestRestoreKeepsAFileTheCheckpointLeftOutForSize restores a checkpoint that left a file out because it was too large then, after
// the file was cut down to a size checkpoints hold, and checks for a restore of the project, of the folder holding the file, of the
// project folder by name and of the file itself, and for a safe restore, that the file is kept with its content, reported as kept and
// never as removed, while a file the checkpoint holds beside it is restored.
func TestRestoreKeepsAFileTheCheckpointLeftOutForSize(t *testing.T) {
	for _, c := range []struct {
		name, file string
		safe       bool
		// Whether the restore changes the file the checkpoint holds beside the one it left out.
		restores bool
	}{
		{name: "project", restores: true},
		{name: "project folder by name", file: ".", restores: true},
		{name: "folder", file: "data", restores: true},
		{name: "file", file: filepath.Join("data", "big.bin")},
		{name: "safe", safe: true, restores: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, wd, sha := leftOutProject(t)
			big, keep := filepath.Join(wd, "data", "big.bin"), filepath.Join(wd, "data", "keep.txt")
			if c.safe {
				// The agent made both changes, so a safe restore takes both for its own to undo.
				s.Record(big)
				s.Record(keep)
			}
			listed := s.Snapshots(t.Context(), wd)
			restored, err := s.Restore(wd, sha, c.file, c.safe)
			if err != nil {
				t.Fatalf("Restore: %v", err)
			}
			if restored.Safe != c.safe {
				t.Fatalf("Safe = %v, want %v", restored.Safe, c.safe)
			}
			holding(t, big, "small")
			if !slices.Equal(restored.Oversize, []string{"data/big.bin"}) {
				t.Fatalf("Oversize = %q, want data/big.bin kept", restored.Oversize)
			}
			if len(restored.Deleted) != 0 || len(restored.FailedDeletes) != 0 {
				t.Fatalf("Deleted = %q, FailedDeletes = %q, want nothing removed", restored.Deleted, restored.FailedDeletes)
			}
			if !c.restores {
				holding(t, keep, "edited")
				if restored.Safety != "" {
					t.Fatalf("Safety = %q, want none for a restore that changed nothing", restored.Safety)
				}
				if after := s.Snapshots(t.Context(), wd); !slices.Equal(after, listed) {
					t.Fatalf("checkpoints = %q, want %q as before", after, listed)
				}
				return
			}
			holding(t, keep, "checkpoint")
			if restored.Safety == "" {
				t.Fatal("Safety is empty for a restore that changed a file")
			}
		})
	}
}

// TestLeftOutPathsOutliveCheckpointPruning takes checkpoints past the project's limit, so the kept ones are replayed as new commits,
// and checks that the oldest kept checkpoint still names the file it left out for its size, and that restoring it keeps that file
// once it was cut down.
func TestLeftOutPathsOutliveCheckpointPruning(t *testing.T) {
	s, wd := fresh(t)
	s.fileMB, s.snapshots = 1, 2
	put(t, filepath.Join(wd, "big.bin"), string(bytes.Repeat([]byte("x"), 2<<20)))
	for _, text := range []string{"one", "two", "three", "four"} {
		put(t, filepath.Join(wd, "a.txt"), text)
		checkpoint(t, s, wd, "a.txt is "+text)
	}
	listed := s.Snapshots(t.Context(), wd)
	if len(listed) != 2 {
		t.Fatalf("checkpoints = %q, want the newest two", listed)
	}
	oldest := listed[1]
	if left := s.unheld(wd, oldest); !slices.Equal(left, []string{"big.bin"}) {
		t.Fatalf("the replayed checkpoint names %q as left out, want big.bin", left)
	}
	if reason := s.why(wd, oldest); reason != "a.txt is three" {
		t.Fatalf("the replayed checkpoint's reason = %q, want it unchanged", reason)
	}
	put(t, filepath.Join(wd, "big.bin"), "small")
	restored, err := s.Restore(wd, oldest, "", false)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	holding(t, filepath.Join(wd, "big.bin"), "small")
	holding(t, filepath.Join(wd, "a.txt"), "three")
	if !slices.Equal(restored.Oversize, []string{"big.bin"}) || len(restored.Deleted) != 0 {
		t.Fatalf("Oversize = %q, Deleted = %q, want big.bin kept and nothing removed", restored.Oversize, restored.Deleted)
	}
}

// TestSnapshotIsTakenWhenOnlyALeftOutFileAppears takes a checkpoint, adds only a file too large for checkpoints, and checks that the
// next snapshot is a new checkpoint naming that file as left out, since the earlier one stands for a moment the file did not exist at.
func TestSnapshotIsTakenWhenOnlyALeftOutFileAppears(t *testing.T) {
	s, wd := fresh(t)
	s.fileMB = 1
	put(t, filepath.Join(wd, "a.txt"), "one")
	first := checkpoint(t, s, wd, "before the large file")
	if again := checkpoint(t, s, wd, "nothing changed"); again != first {
		t.Fatalf("a snapshot of an unchanged project = %s, want the tip %s", again, first)
	}
	put(t, filepath.Join(wd, "big.bin"), string(bytes.Repeat([]byte("x"), 2<<20)))
	second := checkpoint(t, s, wd, "with the large file")
	if second == first {
		t.Fatal("the snapshot taken after a large file appeared is the earlier checkpoint, which does not name it as left out")
	}
	if left := s.unheld(wd, second); !slices.Equal(left, []string{"big.bin"}) {
		t.Fatalf("the checkpoint names %q as left out, want big.bin", left)
	}
	// The second checkpoint stands for a moment the file existed at, so restoring it keeps the file whatever its size is since.
	if err := os.Truncate(filepath.Join(wd, "big.bin"), 5); err != nil {
		t.Fatal(err)
	}
	restored, err := s.Restore(wd, second, "", false)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(wd, "big.bin")); err != nil {
		t.Fatalf("big.bin is gone after restoring the checkpoint that left it out: %v", err)
	}
	if len(restored.Deleted) != 0 {
		t.Fatalf("Deleted = %q, want nothing removed", restored.Deleted)
	}
}
