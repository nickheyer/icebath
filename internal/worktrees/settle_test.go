package worktrees

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// TestSettleKeepsABranchItsTreeLeft verifies Settle preserves a worktree's branch when the worktree detached onto main while the branch
// still holds unmerged commits, and deletes it when those commits are merged into main.
func TestSettleKeepsABranchItsTreeLeft(t *testing.T) {
	t.Run("keeps unmerged branch after tree detached", func(t *testing.T) {
		s := newScratch(t)
		base := s.commit("base", "", 48*time.Hour)
		w := s.commit("unmerged login work", base, 24*time.Hour)
		s.point("refs/heads/main", base)
		s.point("refs/heads/icebath/login", w)

		tree := filepath.Join(s.dir, ".worktrees", "login")
		s.git("worktree", "add", "--quiet", tree, "icebath/login")
		s.gitIn(tree, "checkout", "--quiet", "--detach", "main")

		var said []string
		(&Worktrees{}).Settle(nil, Tree{Path: tree, Branch: "icebath/login", Repo: s.dir}, "", func(line string) {
			said = append(said, line)
		})
		if fsx.Exists(tree) {
			t.Error("worktree directory still exists, want it removed")
		}
		s.branches([]string{"icebath/login"}, nil)
		if got := s.git("rev-parse", "refs/heads/icebath/login"); got != w {
			t.Errorf("icebath/login = %s, want %s", got, w)
		}
		if !slices.ContainsFunc(said, func(line string) bool { return strings.HasPrefix(line, "  Kept branch icebath/login, because") }) {
			t.Errorf("say lines = %v, want line starting \"  Kept branch icebath/login, because\"", said)
		}
	})

	t.Run("deletes merged branch after tree detached", func(t *testing.T) {
		s := newScratch(t)
		base := s.commit("base", "", 48*time.Hour)
		w := s.commit("merged login work", base, 24*time.Hour)
		s.point("refs/heads/main", s.commit("main with login", w, 12*time.Hour))
		s.point("refs/heads/icebath/login", w)

		tree := filepath.Join(s.dir, ".worktrees", "login")
		s.git("worktree", "add", "--quiet", tree, "icebath/login")
		s.gitIn(tree, "checkout", "--quiet", "--detach", "main")

		var said []string
		(&Worktrees{}).Settle(nil, Tree{Path: tree, Branch: "icebath/login", Repo: s.dir}, "", func(line string) {
			said = append(said, line)
		})
		if fsx.Exists(tree) {
			t.Error("worktree directory still exists, want it removed")
		}
		s.branches(nil, []string{"icebath/login"})
		if slices.ContainsFunc(said, func(line string) bool { return strings.Contains(line, "Kept branch") }) {
			t.Errorf("say lines = %v, want no Kept branch line", said)
		}
	})
}

// TestSettleReportsAFailedRemoval verifies Settle and discard report removal errors and do not delete the branch when git cannot remove the path.
func TestSettleReportsAFailedRemoval(t *testing.T) {
	s1 := newScratch(t)
	base1 := s1.commit("base1", "", 48*time.Hour)
	s1.point("refs/heads/main", base1)
	s1.point("refs/heads/icebath/x", base1)

	// A clean linked worktree registered under a different repository passes Dirty and Unpushed, then fails git worktree remove under s1.
	s2 := newScratch(t)
	base2 := s2.commit("base2", "", 48*time.Hour)
	s2.point("refs/heads/main", base2)
	otherTree := filepath.Join(s2.dir, ".worktrees", "foreign")
	s2.git("worktree", "add", "--quiet", "-b", "foreign", otherTree, base2)

	var settleLines []string
	(&Worktrees{}).Settle(nil, Tree{Path: otherTree, Branch: "icebath/x", Repo: s1.dir}, "", func(line string) {
		settleLines = append(settleLines, line)
	})
	if !slices.ContainsFunc(settleLines, func(line string) bool { return strings.HasPrefix(line, "⚠ Kept worktree") }) {
		t.Errorf("Settle say = %v, want line starting \"⚠ Kept worktree\"", settleLines)
	}
	s1.branches([]string{"icebath/x"}, nil)
	if !fsx.IsDir(otherTree) {
		t.Error("foreign worktree disappeared after failed Settle")
	}

	var discardLines []string
	(&Worktrees{}).discard(Tree{Path: otherTree, Branch: "icebath/x", Repo: s1.dir}, func(line string) {
		discardLines = append(discardLines, line)
	})
	if !slices.ContainsFunc(discardLines, func(line string) bool { return strings.HasPrefix(line, "✗ Failed to remove worktree") }) {
		t.Errorf("discard say = %v, want line starting \"✗ Failed to remove worktree\"", discardLines)
	}
	s1.branches([]string{"icebath/x"}, nil)
}

// TestDiscardDeletesOnlyTheBranchTheTreeIsOn verifies discard deletes the branch with unpushed commits only while checked out in the tree.
func TestDiscardDeletesOnlyTheBranchTheTreeIsOn(t *testing.T) {
	t.Run("checked out branch is deleted", func(t *testing.T) {
		s := newScratch(t)
		base := s.commit("base", "", 48*time.Hour)
		w := s.commit("unpushed work", base, 24*time.Hour)
		s.point("refs/heads/main", base)
		s.point("refs/heads/icebath/x", w)

		tree := filepath.Join(s.dir, ".worktrees", "x")
		s.git("worktree", "add", "--quiet", tree, "icebath/x")

		(&Worktrees{}).discard(Tree{Path: tree, Branch: "icebath/x", Repo: s.dir}, func(string) {})
		if fsx.Exists(tree) {
			t.Error("worktree directory still exists, want it removed")
		}
		s.branches(nil, []string{"icebath/x"})
	})

	t.Run("detached tree keeps unpushed branch", func(t *testing.T) {
		s := newScratch(t)
		base := s.commit("base", "", 48*time.Hour)
		w := s.commit("unpushed work", base, 24*time.Hour)
		s.point("refs/heads/main", base)
		s.point("refs/heads/icebath/x", w)

		tree := filepath.Join(s.dir, ".worktrees", "x")
		s.git("worktree", "add", "--quiet", tree, "icebath/x")
		s.gitIn(tree, "checkout", "--quiet", "--detach", "main")

		var said []string
		(&Worktrees{}).discard(Tree{Path: tree, Branch: "icebath/x", Repo: s.dir}, func(line string) {
			said = append(said, line)
		})
		if fsx.Exists(tree) {
			t.Error("worktree directory still exists, want it removed")
		}
		s.branches([]string{"icebath/x"}, nil)
		if !slices.ContainsFunc(said, func(line string) bool { return strings.HasPrefix(line, "  Kept branch icebath/x, because") }) {
			t.Errorf("discard say = %v, want line starting \"  Kept branch icebath/x, because\"", said)
		}
	})
}
