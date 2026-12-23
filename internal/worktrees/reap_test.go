package worktrees

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// TestReapKeepsATreeThatMovedSinceItWasChecked verifies reapOne keeps a worktree when HEAD moved, deletes an unchanged one and its
// branch, and keeps a protected branch when removing its worktree.
func TestReapKeepsATreeThatMovedSinceItWasChecked(t *testing.T) {
	s := newScratch(t)
	base := s.commit("base", "", 48*time.Hour)
	inMain := s.commit("merged commit", base, 24*time.Hour)
	s.point("refs/heads/main", s.commit("main tip", inMain, 12*time.Hour))

	if err := os.MkdirAll(filepath.Join(s.dir, ".worktrees"), 0o755); err != nil {
		t.Fatal(err)
	}

	movedTree := filepath.Join(s.dir, ".worktrees", "icebath-1a2b3c4d")
	s.git("worktree", "add", "--quiet", "-b", "icebath/icebath-1a2b3c4d", movedTree, inMain)
	vMoved := pruneVerdict{candidate: candidate{entry: movedTree}, verdict: "reap", head: inMain}
	s.gitIn(movedTree, "commit", "--allow-empty", "-m", "new work after check")

	if _, err := (&Worktrees{}).reapOne(s.dir, vMoved); err != nil {
		t.Fatalf("reapOne(moved) err = %v", err)
	}
	if !fsx.IsDir(movedTree) {
		t.Error("moved worktree directory was removed, want it kept")
	}
	s.branches([]string{"icebath/icebath-1a2b3c4d"}, nil)

	unchangedTree := filepath.Join(s.dir, ".worktrees", "icebath-2b3c4d5e")
	s.git("worktree", "add", "--quiet", "-b", "icebath/icebath-2b3c4d5e", unchangedTree, inMain)
	vUnchanged := pruneVerdict{candidate: candidate{entry: unchangedTree}, verdict: "reap", head: inMain}
	if _, err := (&Worktrees{}).reapOne(s.dir, vUnchanged); err != nil {
		t.Fatalf("reapOne(unchanged) err = %v", err)
	}
	if fsx.Exists(unchangedTree) {
		t.Error("unchanged worktree directory still exists, want it removed")
	}
	s.branches(nil, []string{"icebath/icebath-2b3c4d5e"})

	developTree := filepath.Join(s.dir, ".worktrees", "icebath-3c4d5e6f")
	s.git("worktree", "add", "--quiet", "-b", "develop", developTree, inMain)
	vDevelop := pruneVerdict{candidate: candidate{entry: developTree}, verdict: "reap", head: inMain}
	if _, err := (&Worktrees{}).reapOne(s.dir, vDevelop); err != nil {
		t.Fatalf("reapOne(develop) err = %v", err)
	}
	if fsx.Exists(developTree) {
		t.Error("develop worktree directory still exists, want it removed")
	}
	s.branches([]string{"develop"}, nil)
}

// TestArchiveThenRemoveKeepsABranchThatMoved verifies the archive-and-remove branch rule: an unpublished branch at the archived head is
// deleted, while a branch present on origin is kept and reported in KeptBranch.
func TestArchiveThenRemoveKeepsABranchThatMoved(t *testing.T) {
	ageTree := func(t *testing.T, s *scratch, tree string) {
		t.Helper()
		gitDir := s.gitIn(tree, "rev-parse", "--absolute-git-dir")
		past := time.Now().Add(-time.Hour)
		for _, p := range []string{filepath.Join(gitDir, "HEAD"), filepath.Join(gitDir, "logs", "HEAD")} {
			_ = os.Chtimes(p, past, past)
		}
	}

	t.Run("unpublished branch is deleted", func(t *testing.T) {
		s := newScratch(t)
		base := s.commit("base", "", 48*time.Hour)
		work := s.commit("unpushed work", base, 24*time.Hour)
		s.point("refs/heads/main", base)
		s.point("refs/heads/icebath/archive-local", work)

		tree := filepath.Join(s.dir, ".worktrees", "archive-local")
		s.git("worktree", "add", "--quiet", tree, "icebath/archive-local")
		ageTree(t, s, tree)

		heads := func() (map[string]string, bool) { return map[string]string{}, true }
		removal, err := (&Worktrees{}).ArchiveThenRemove(nil, s.dir, tree, "test archive", 50, false, heads, false, os.Getpid())
		if err != nil {
			t.Fatalf("ArchiveThenRemove() err = %v", err)
		}
		if !removal.Removed {
			t.Fatalf("Removed = false (why=%q), want true", removal.WhyKept)
		}
		if removal.KeptBranch != "" {
			t.Errorf("KeptBranch = %q, want empty", removal.KeptBranch)
		}
		if fsx.Exists(tree) {
			t.Error("worktree directory still exists, want it removed")
		}
		if !s.exists(removal.Ref) {
			t.Errorf("archive ref %s does not exist", removal.Ref)
		}
		s.branches(nil, []string{"icebath/archive-local"})
	})

	t.Run("published branch is kept", func(t *testing.T) {
		s := newScratch(t)
		base := s.commit("base", "", 48*time.Hour)
		work := s.commit("pushed work", base, 24*time.Hour)
		s.point("refs/heads/main", base)
		s.git("remote", "add", "origin", "https://example.invalid/repo.git")
		s.point("refs/heads/icebath/archive-remote", work)
		s.point("refs/remotes/origin/icebath/archive-remote", work)

		tree := filepath.Join(s.dir, ".worktrees", "archive-remote")
		s.git("worktree", "add", "--quiet", tree, "icebath/archive-remote")
		ageTree(t, s, tree)

		heads := func() (map[string]string, bool) { return map[string]string{}, true }
		removal, err := (&Worktrees{}).ArchiveThenRemove(nil, s.dir, tree, "test archive", 50, false, heads, false, os.Getpid())
		if err != nil {
			t.Fatalf("ArchiveThenRemove() err = %v", err)
		}
		if !removal.Removed {
			t.Fatalf("Removed = false (why=%q), want true", removal.WhyKept)
		}
		if removal.KeptBranch != "icebath/archive-remote" {
			t.Errorf("KeptBranch = %q, want icebath/archive-remote", removal.KeptBranch)
		}
		if fsx.Exists(tree) {
			t.Error("worktree directory still exists, want it removed")
		}
		s.branches([]string{"icebath/archive-remote"}, nil)
	})
}
