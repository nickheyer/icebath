package worktrees

import (
	"maps"
	"path/filepath"
	"testing"
	"time"
)

// spaced is a branch name ending in a non-breaking space, which git allows and which a Unicode-aware trim turns into feature.
const spaced = "feature "

// TestBranchNamesKeepTheirSpaces verifies that a branch with a name ending in a non-breaking space is read by its own name everywhere: as
// the current branch, in an archive's metadata, as the trunk of a repository without remotes, among origin's heads and in the branch
// audit, so the unmerged branch named like it without the space is kept.
func TestBranchNamesKeepTheirSpaces(t *testing.T) {
	s := newScratch(t)
	base := s.commit("base", "", 72*time.Hour)
	merged := s.commit("work main has", base, 48*time.Hour)
	s.point("refs/heads/main", s.commit("main", merged, 47*time.Hour))
	s.point("refs/heads/"+spaced, merged)
	s.point("refs/heads/feature", s.commit("work only feature holds", base, 46*time.Hour))
	tree := filepath.Join(t.TempDir(), "spaced")
	s.git("worktree", "add", "--quiet", tree, spaced)
	if got := currentBranch(t.Context(), tree, time.Minute); got != spaced {
		t.Errorf("currentBranch() = %q, want %q", got, spaced)
	}
	archive, err := Snapshot(s.dir, tree, "spaced review", 0)
	if err != nil {
		t.Fatal(err)
	}
	if archive.Meta.Branch != spaced {
		t.Errorf("Snapshot() recorded branch %q, want %q", archive.Meta.Branch, spaced)
	}
	s.git("worktree", "remove", "--force", tree)
	records, err := (&Worktrees{}).Branches(t.Context(), nil, s.dir, false)
	if err != nil {
		t.Fatal(err)
	}
	verdicts := map[string]string{}
	for _, record := range records {
		verdicts[record.Name] = record.Verdict
	}
	want := map[string]string{"main": "keep", "feature": "keep", spaced: "delete"}
	if !maps.Equal(verdicts, want) {
		t.Fatalf("Branches() = %q, want %q", verdicts, want)
	}
	ReclaimBranches(s.dir, false, records)
	s.branches([]string{"main", "feature"}, []string{spaced})

	trunkless := newScratch(t)
	work := trunkless.commit("work on a trunk named with a space", "", 48*time.Hour)
	trunkless.point("refs/heads/trunk ", work)
	trunkless.point("refs/heads/trunk", trunkless.commit("other work", "", 47*time.Hour))
	trunkless.git("symbolic-ref", "HEAD", "refs/heads/trunk ")
	if got, err := localTrunk(t.Context(), trunkless.dir, time.Minute); err != nil || got != "refs/heads/trunk " {
		t.Errorf("localTrunk() = %q, %v, want refs/heads/trunk ", got, err)
	}

	clone := newScratch(t)
	clone.git("remote", "add", "origin", s.dir)
	heads := remoteHeads(t.Context(), clone.dir, nil, time.Minute)
	if _, ok := heads[spaced]; ok {
		t.Errorf("remoteHeads() = %q, want no %q after it was deleted", heads, spaced)
	}
	if heads["feature"] == "" || heads["main"] == "" {
		t.Errorf("remoteHeads() = %q, want feature and main", heads)
	}
	s.point("refs/heads/"+spaced, merged)
	if got := remoteHeads(t.Context(), clone.dir, nil, time.Minute)[spaced]; got != merged {
		t.Errorf("remoteHeads()[%q] = %q, want %s", spaced, got, merged)
	}
}

// remoteAhead returns a repository with a local repository as origin, where main is one commit ahead of the origin/main last fetched,
// and with a local branch and a tag both named origin/main at the old commit. It also returns origin's new commit.
func remoteAhead(t *testing.T) (*scratch, string) {
	t.Helper()
	origin := newScratch(t)
	old := origin.commit("old", "", 48*time.Hour)
	origin.point("refs/heads/main", old)
	local := newScratch(t)
	local.git("remote", "add", "origin", origin.dir)
	local.git("fetch", "--quiet", "origin", "+refs/heads/main:refs/remotes/origin/main")
	local.point("refs/heads/main", old)
	local.point("refs/heads/origin/main", old)
	local.point("refs/tags/origin/main", old)
	ahead := origin.commit("new", old, 24*time.Hour)
	origin.point("refs/heads/main", ahead)
	return local, ahead
}

// TestBaseIsTheFullRemoteTrackingRef verifies that a new worktree is based on origin's latest main by its full remote-tracking ref,
// whether the base comes from the branch's upstream, from origin/HEAD or from origin's own HEAD, while a local branch and a tag named
// origin/main point at an older commit.
func TestBaseIsTheFullRemoteTrackingRef(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(s *scratch)
	}{
		{"upstream", func(s *scratch) {
			s.git("config", "branch.main.remote", "origin")
			s.git("config", "branch.main.merge", "refs/heads/main")
		}},
		{"origin HEAD", func(s *scratch) { s.git("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main") }},
		{"origin's own HEAD", func(*scratch) {}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, ahead := remoteAhead(t)
			c.setup(s)
			ref, label := base(s.dir, nil, time.Minute, 0)
			if ref != "refs/remotes/origin/main" || label != "origin/main, fetched just now" {
				t.Fatalf("base() = %q, %q, want refs/remotes/origin/main, \"origin/main, fetched just now\"", ref, label)
			}
			path := filepath.Join(t.TempDir(), "based")
			used, _, ok := add(s.dir, path, "icebath/based", ref, label, func(string) {})
			if !ok || used != ref {
				t.Fatalf("add() = %q, %v, want %q", used, ok, ref)
			}
			result, err := run(t.Context(), path, s.env, time.Minute, "rev-parse", "HEAD")
			if err != nil || result.Code != 0 {
				t.Fatalf("rev-parse HEAD in the new worktree: %v", err)
			}
			if head := result.Stdout[:len(result.Stdout)-1]; head != ahead {
				t.Errorf("the new worktree is at %s, want origin's new commit %s", head, ahead)
			}
		})
	}
}
