package worktrees

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// TestReclaimBranchesKeepsABranchThatMoved verifies ReclaimBranches refuses to delete a branch when its tip moved after Branches checked it.
func TestReclaimBranchesKeepsABranchThatMoved(t *testing.T) {
	s := newScratch(t)
	ctx := t.Context()
	base := s.commit("base", "", 48*time.Hour)
	merged := s.commit("merged release", base, 24*time.Hour)
	s.point("refs/heads/main", s.commit("main after release", merged, 12*time.Hour))
	s.point("refs/heads/release", merged)

	records, err := (&Worktrees{}).Branches(ctx, nil, s.dir, false)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, r := range records {
		if r.Name == "release" {
			found = true
			if r.Verdict != "delete" {
				t.Fatalf("release verdict = %q, want delete", r.Verdict)
			}
		}
	}
	if !found {
		t.Fatalf("Branches() did not list release: %+v", records)
	}

	moved := s.commit("new unmerged release work", merged, time.Hour)
	s.point("refs/heads/release", moved)

	actions := ReclaimBranches(s.dir, false, records)
	wantAction := "Did not delete branch release, because it moved since it was checked."
	if !slices.Contains(actions, wantAction) {
		t.Fatalf("ReclaimBranches() actions = %v, want %q", actions, wantAction)
	}
	s.branches([]string{"release"}, nil)
	if got := s.git("rev-parse", "refs/heads/release"); got != moved {
		t.Errorf("release tip = %s, want %s", got, moved)
	}
}

// TestReclaimKeepsATreeThatMovedSinceTheAudit verifies Reclaim keeps a worktree that gained a commit after Audit classified it as reap.
func TestReclaimKeepsATreeThatMovedSinceTheAudit(t *testing.T) {
	s := newScratch(t)
	ctx := t.Context()
	base := s.commit("base", "", 48*time.Hour)
	s.point("refs/heads/main", base)

	treePath := filepath.Join(s.dir, ".worktrees", "icebath-audit")
	s.git("worktree", "add", "--quiet", "-b", "icebath/icebath-audit", treePath, base)

	w, cfg := newTestWorktrees(t)
	records, err := w.Audit(ctx, cfg, s.dir, false, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Verdict != "reap" {
		t.Fatalf("Audit() = %+v, want single reap record", records)
	}

	s.gitIn(treePath, "commit", "--allow-empty", "-m", "commit after audit")
	actions := w.Reclaim(cfg, s.dir, false, records)
	want := []string{"Kept icebath-audit, because its commit changed since it was checked."}
	if !slices.Equal(actions, want) {
		t.Fatalf("Reclaim() actions = %v, want %v", actions, want)
	}
	if !fsx.IsDir(treePath) {
		t.Error("worktree directory was removed after moving, want it kept")
	}
	s.branches([]string{"icebath/icebath-audit"}, nil)
}

// TestBranchesFailsClosedWithoutAWorktreeListing verifies Branches classifies symbolic branch aliases the same way as their targets.
func TestBranchesFailsClosedWithoutAWorktreeListing(t *testing.T) {
	s := newScratch(t)
	ctx := t.Context()
	base := s.commit("base", "", 48*time.Hour)
	merged := s.commit("merged release", base, 24*time.Hour)
	unmerged := s.commit("unmerged topic", base, 24*time.Hour)
	s.point("refs/heads/main", s.commit("main after release", merged, 12*time.Hour))
	s.point("refs/heads/release", merged)
	s.point("refs/heads/topic", unmerged)
	s.git("symbolic-ref", "refs/heads/alias", "refs/heads/release")
	s.git("symbolic-ref", "refs/heads/alias-topic", "refs/heads/topic")

	records, err := (&Worktrees{}).Branches(ctx, nil, s.dir, false)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]BranchRecord{}
	for _, r := range records {
		byName[r.Name] = r
	}
	for alias, target := range map[string]string{"alias": "release", "alias-topic": "topic"} {
		a, okA := byName[alias]
		tgt, okT := byName[target]
		if !okA || !okT {
			t.Fatalf("missing record for %s (%v) or %s (%v) in %+v", alias, okA, target, okT, byName)
		}
		if a.Verdict != tgt.Verdict || a.Reason != tgt.Reason {
			t.Errorf("%s = (%q, %q), want same as %s (%q, %q)", alias, a.Verdict, a.Reason, target, tgt.Verdict, tgt.Reason)
		}
	}
}
