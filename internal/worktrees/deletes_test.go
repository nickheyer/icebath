package worktrees

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDeleteAtDeletesOnlyAtTheProvenCommit verifies that deleteAt deletes a branch only while it still points at the verified commit,
// and refuses moved, missing, protected, checked-out, or non-commit-SHA requests.
func TestDeleteAtDeletesOnlyAtTheProvenCommit(t *testing.T) {
	s := newScratch(t)
	ctx := t.Context()
	base := s.commit("base", "", 48*time.Hour)
	a := s.commit("commit a", base, 24*time.Hour)
	b := s.commit("commit b", a, 12*time.Hour)
	s.point("refs/heads/main", base)
	s.point("refs/heads/icebath/icebath-a", a)

	if ok, why := deleteAt(ctx, s.dir, "icebath/icebath-a", a, time.Minute); !ok || why != "" {
		t.Fatalf("deleteAt(a) = (%v, %q), want (true, \"\")", ok, why)
	}
	s.branches([]string{"main"}, []string{"icebath/icebath-a"})

	// Recreate the branch at B and try deleting with stale tip A.
	s.point("refs/heads/icebath/icebath-a", b)
	if ok, why := deleteAt(ctx, s.dir, "icebath/icebath-a", a, time.Minute); ok || why != "it moved since it was checked" {
		t.Fatalf("deleteAt(stale tip) = (%v, %q), want (false, \"it moved since it was checked\")", ok, why)
	}
	if got := s.git("rev-parse", "refs/heads/icebath/icebath-a"); got != b {
		t.Fatalf("icebath/icebath-a = %s, want %s", got, b)
	}

	if ok, why := deleteAt(ctx, s.dir, "icebath/missing", a, time.Minute); ok || why != "it no longer exists" {
		t.Fatalf("deleteAt(missing) = (%v, %q), want (false, \"it no longer exists\")", ok, why)
	}

	if ok, why := deleteAt(ctx, s.dir, "main", base, time.Minute); ok || why != "it is a protected branch" {
		t.Fatalf("deleteAt(main) = (%v, %q), want (false, \"it is a protected branch\")", ok, why)
	}
	s.branches([]string{"main"}, nil)

	for _, badTip := range []string{"HEAD", ""} {
		if ok, _ := deleteAt(ctx, s.dir, "icebath/icebath-a", badTip, time.Minute); ok {
			t.Fatalf("deleteAt(tip=%q) = true, want false", badTip)
		}
		if got := s.git("rev-parse", "refs/heads/icebath/icebath-a"); got != b {
			t.Fatalf("icebath/icebath-a changed after bad tip %q: got %s, want %s", badTip, got, b)
		}
	}

	tree := filepath.Join(t.TempDir(), "checked-out")
	s.git("worktree", "add", "--quiet", tree, "icebath/icebath-a")
	if ok, why := deleteAt(ctx, s.dir, "icebath/icebath-a", b, time.Minute); ok || !strings.HasPrefix(why, "git refused to delete it") {
		t.Fatalf("deleteAt(checked out) = (%v, %q), want false with \"git refused to delete it...\"", ok, why)
	}
	s.branches([]string{"icebath/icebath-a"}, nil)
}

// TestDeletedFromReadsTheCommitGitReports verifies the regex that extracts the deleted commit SHA from git branch -D output.
func TestDeletedFromReadsTheCommitGitReports(t *testing.T) {
	m := deletedFrom().FindStringSubmatch("Deleted branch a (was 1a2b3c4).\n")
	if len(m) < 2 || m[1] != "1a2b3c4" {
		t.Fatalf("match for simple branch = %v, want 1a2b3c4", m)
	}

	m = deletedFrom().FindStringSubmatch("Deleted branch x (was beef). (was 9876543).\n")
	if len(m) < 2 || m[1] != "9876543" {
		t.Fatalf("match for branch with parenthesized text = %v, want 9876543", m)
	}

	if m := deletedFrom().FindStringSubmatch("Deleted branch a (was refs/heads/b).\n"); m != nil {
		t.Fatalf("match for symbolic ref target = %v, want nil", m)
	}
}

// TestDropBranchNeedsAnotherKeeper verifies that DropBranch requires a keeping ref outside the branch's namespace and protects trunk branches.
func TestDropBranchNeedsAnotherKeeper(t *testing.T) {
	s := newScratch(t)
	ctx := t.Context()
	base := s.commit("base", "", 48*time.Hour)
	c := s.commit("unpushed work", base, 24*time.Hour)
	s.point("refs/heads/main", base)
	s.point("refs/heads/wt/one", c)
	s.point("refs/heads/wt/two", c)

	if why := DropBranch(ctx, s.dir, "wt/one"); why == "" {
		t.Fatal("DropBranch(wt/one) = \"\", want non-empty refusal when only wt/two holds commit")
	}
	s.branches([]string{"wt/one", "wt/two"}, nil)

	s.point("refs/remotes/origin/x", c)
	if why := DropBranch(ctx, s.dir, "wt/one"); why != "" {
		t.Fatalf("DropBranch(wt/one) with remote keeper = %q, want \"\"", why)
	}
	s.branches([]string{"wt/two"}, []string{"wt/one"})

	if why := DropBranch(ctx, s.dir, "wt/missing"); why != "" {
		t.Fatalf("DropBranch(missing) = %q, want \"\"", why)
	}

	s.point("refs/heads/feature", base)
	if why := DropBranch(ctx, s.dir, "main"); why != "it is a protected branch" {
		t.Fatalf("DropBranch(main) = %q, want \"it is a protected branch\"", why)
	}
	s.branches([]string{"main", "feature"}, nil)
}
