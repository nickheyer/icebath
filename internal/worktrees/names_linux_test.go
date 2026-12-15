package worktrees

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// These cases name branches and files with bytes that are not UTF-8 and files with names ending in a space, which Linux file systems
// store as given.

// TestNamesThatAreNotUTF8AreNeverDeleted verifies that a merged subagent branch with a name that is not UTF-8 is kept by the orphan sweep
// and the branch audit. git output reads it with U+FFFD, the name of a second, unmerged branch, which deleting by that name would
// destroy.
func TestNamesThatAreNotUTF8AreNeverDeleted(t *testing.T) {
	s := newScratch(t)
	base := s.commit("base", "", 72*time.Hour)
	merged := s.commit("merged work", base, 48*time.Hour)
	s.point("refs/heads/main", s.commit("main", merged, 47*time.Hour))
	s.point("refs/heads/icebath-subagent/x\xff", merged)
	literal := "icebath-subagent/x�"
	s.point("refs/heads/"+literal, s.commit("work only this branch holds", base, 46*time.Hour))
	orphanBranches(s.dir, nil)
	s.branches([]string{"main", "icebath-subagent/x\xff", literal}, nil)
	records, err := (&Worktrees{}).Branches(t.Context(), nil, s.dir, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if record.Name == literal && record.Verdict != "keep" {
			t.Errorf("Branches() marked %q %s: %s, want keep", record.Name, record.Verdict, record.Reason)
		}
	}
	ReclaimBranches(s.dir, false, records)
	s.branches([]string{"main", "icebath-subagent/x\xff", literal}, nil)
	tree := filepath.Join(t.TempDir(), "unnamed")
	s.git("worktree", "add", "--quiet", tree, "icebath-subagent/x\xff")
	if got := currentBranch(t.Context(), tree, time.Minute); got != "" {
		t.Errorf("currentBranch() = %q, want nothing for a name that is not UTF-8", got)
	}
	archive, err := Snapshot(s.dir, tree, "unnamed review", 0)
	if err != nil {
		t.Fatal(err)
	}
	if archive.Meta.Branch != "" {
		t.Errorf("Snapshot() recorded branch %q, want none for a name that is not UTF-8", archive.Meta.Branch)
	}
}

// TestUntrackedFilesAreListedAsNamed verifies that the untracked files a worktree removal archives are listed exactly as they are on
// disk: a name ending in a space keeps it, and a name with non-ASCII letters is not quoted.
func TestUntrackedFilesAreListedAsNamed(t *testing.T) {
	s := newScratch(t)
	names := []string{"café.txt", "notes ", "plain.txt"}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(s.dir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tracked, others := dirtySplit(t.Context(), s.dir)
	slices.Sort(others)
	if tracked || !slices.Equal(others, names) {
		t.Errorf("dirtySplit() = %v, %q, want false, %q", tracked, others, names)
	}
}
