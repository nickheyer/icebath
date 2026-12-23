package worktrees

import (
	"path/filepath"
	"testing"
	"time"

	worktreesconfig "github.com/lotekrelay/icebath/v2/internal/worktrees/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// TestInspectCountsCommitsOnTheTreesBranch verifies inspectSubagent counts commits on the worktree's own branch even after HEAD detaches,
// FinishSubagent keeps committed trees when archiving is off and prunes clean empty trees, and a hand-deleted branch leaves HEAD proven at 0.
func TestInspectCountsCommitsOnTheTreesBranch(t *testing.T) {
	s := newScratch(t)
	base := s.commit("base", "", 48*time.Hour)
	s.point("refs/heads/main", base)

	w, cfg := newTestWorktrees(t)
	if err := cfg.Set(worktreesconfig.ArchiveDirty, false); err != nil {
		t.Fatal(err)
	}

	tree1Path := filepath.Join(s.dir, ".worktrees", "subagent-a")
	s.git("worktree", "add", "--quiet", "-b", "icebath-subagent/subagent-a", tree1Path, base)
	s.gitIn(tree1Path, "commit", "--allow-empty", "-m", "subagent commit")
	s.gitIn(tree1Path, "checkout", "--quiet", "--detach", base)

	tree1 := Tree{Path: tree1Path, Branch: "icebath-subagent/subagent-a", Repo: s.dir, Base: base}
	inspected, proven := inspectSubagent(tree1)
	if !proven || inspected.Commits != 1 || inspected.Dirty {
		t.Fatalf("inspectSubagent(detached after branch commit) = (%+v, %v), want commits=1 dirty=false proven=true", inspected, proven)
	}

	finished := w.FinishSubagent(cfg, tree1)
	if finished.Pruned || finished.Commits != 1 {
		t.Fatalf("FinishSubagent(archiving off) = %+v, want pruned=false commits=1", finished)
	}
	if !fsx.IsDir(tree1.Path) {
		t.Error("subagent tree was removed with archiving off, want it kept")
	}
	s.branches([]string{"icebath-subagent/subagent-a"}, nil)

	// Deleting the branch by hand while HEAD stays detached at base still yields a proven inspection with 0 commits.
	s.git("branch", "-D", "icebath-subagent/subagent-a")
	afterDelete, proven := inspectSubagent(tree1)
	if !proven || afterDelete.Commits != 0 || afterDelete.Dirty {
		t.Fatalf("inspectSubagent(branch deleted) = (%+v, %v), want commits=0 dirty=false proven=true", afterDelete, proven)
	}

	// A clean tree with no commits beyond base is pruned along with its branch.
	tree2Path := filepath.Join(s.dir, ".worktrees", "subagent-b")
	s.git("worktree", "add", "--quiet", "-b", "icebath-subagent/subagent-b", tree2Path, base)
	tree2 := Tree{Path: tree2Path, Branch: "icebath-subagent/subagent-b", Repo: s.dir, Base: base}
	pruned := w.FinishSubagent(cfg, tree2)
	if !pruned.Pruned || pruned.Commits != 0 {
		t.Fatalf("FinishSubagent(clean empty) = %+v, want pruned=true commits=0", pruned)
	}
	if fsx.Exists(tree2.Path) {
		t.Error("clean unused subagent tree still exists, want it removed")
	}
	s.branches(nil, []string{"icebath-subagent/subagent-b"})
}
