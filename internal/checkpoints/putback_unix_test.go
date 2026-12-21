//go:build unix

package checkpoints

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAFailedRestoreLeavesTheFilesItCouldNotWriteAsGitKnewThem restores a checkpoint over a file in a folder nobody may write, so the
// checkout fails there after it rewrote another file, and checks that the restore puts that other file back, says so, and leaves the
// store's index holding the file it could not write as git recorded it before: the index saved before the checkout is put back, so
// putting the files back neither writes that file again nor makes the next checkpoint read it, as the index of the failed checkout,
// which has no record of it on disk, would.
func TestAFailedRestoreLeavesTheFilesItCouldNotWriteAsGitKnewThem(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("the superuser writes in every folder")
	}
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "target")
	put(t, filepath.Join(wd, "shut", "f.txt"), "target")
	target := checkpoint(t, s, wd, "target")
	put(t, filepath.Join(wd, "a.txt"), "before")
	put(t, filepath.Join(wd, "shut", "f.txt"), "before")
	checkpoint(t, s, wd, "before")
	shut := filepath.Join(wd, "shut")
	if err := os.Chmod(shut, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(shut, 0o755) })
	_, err := s.Restore(wd, target, "", false)
	if err == nil || !strings.Contains(err.Error(), "Your files were restored to their previous state.") {
		t.Fatalf("Restore over a folder nobody may write gave %v, want a failure that put the files back", err)
	}
	holding(t, filepath.Join(wd, "a.txt"), "before")
	holding(t, filepath.Join(wd, "shut", "f.txt"), "before")
	ok, listed, errs := s.git(wd, step{index: s.index(hash(wd))}, "diff-files", "--name-only", "-z")
	if !ok {
		t.Fatalf("diff-files failed: %s", errs)
	}
	if listed != "" {
		t.Fatalf("after the failed restore the store's index has no record on disk of %q, want every file as git recorded it",
			strings.Split(strings.TrimSuffix(listed, "\x00"), "\x00"))
	}
}

// TestAMarkAndADiffReadEveryFileWhenTheStoreIndexCannotBeRead makes the store's index of a project unreadable and checks that a mark
// and a diff are still made, from every file as it reads: the index only spares git reading unchanged files again.
func TestAMarkAndADiffReadEveryFileWhenTheStoreIndexCannotBeRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("the superuser reads every file")
	}
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "checkpoint")
	sha := checkpoint(t, s, wd, "a.txt")
	put(t, filepath.Join(wd, "a.txt"), "edited")
	index := s.index(hash(wd))
	if err := os.Chmod(index, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(index, 0o600) })
	mark := s.Mark(t.Context(), wd)
	if mark.Tree == "" {
		t.Fatal("Mark made no mark while the store's index could not be read")
	}
	defer s.Discard(mark)
	ok, held, errs := s.git(s.base, step{env: s.objectsIn(s.folder(mark))}, "cat-file", "blob", mark.Tree+":a.txt")
	if !ok || held != "edited" {
		t.Fatalf("the mark holds a.txt as %q (%s), want it as it reads now", held, errs)
	}
	diff, err := s.Diff(t.Context(), wd, sha)
	if err != nil {
		t.Fatalf("Diff gave %v while the store's index could not be read, want the change to a.txt", err)
	}
	if !strings.Contains(diff.Patch, "+edited") {
		t.Fatalf("Diff gave the patch %q, want the change to a.txt", diff.Patch)
	}
}
