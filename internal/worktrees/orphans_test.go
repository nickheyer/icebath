package worktrees

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// scratch is a temporary repository with main as HEAD, driven through the package's own git helpers.
type scratch struct {
	t   *testing.T
	dir string
	env map[string]string
	// Empty tree every test commit records
	tree string
}

// newScratch creates an empty repository whose HEAD names main.
func newScratch(t *testing.T) *scratch {
	t.Helper()
	s := &scratch{t: t, dir: t.TempDir(), env: plain()}
	maps.Copy(s.env, map[string]string{"GIT_AUTHOR_NAME": "Tester", "GIT_AUTHOR_EMAIL": "tester@localhost", "GIT_COMMITTER_NAME": "Tester",
		"GIT_COMMITTER_EMAIL": "tester@localhost"})
	s.git("init", "--quiet", "--initial-branch=main")
	s.tree = s.git("mktree")
	return s
}

// git runs git in the repository and returns its trimmed output, failing the test when git fails.
func (s *scratch) git(args ...string) string {
	s.t.Helper()
	return s.gitWith(s.env, nil, args...)
}

// gitIn runs git in dir using the scratch environment and returns its trimmed output, failing the test when git fails.
func (s *scratch) gitIn(dir string, args ...string) string {
	s.t.Helper()
	result, err := archiveRun(s.t.Context(), dir, s.env, time.Minute, nil, args...)
	if err != nil {
		s.t.Fatalf("git -C %s %s: %v", dir, strings.Join(args, " "), err)
	}
	if result.Code != 0 {
		s.t.Fatalf("git -C %s %s exited with %d: %s", dir, strings.Join(args, " "), result.Code, strings.TrimSpace(result.Stderr))
	}
	return strings.TrimSpace(result.Stdout)
}

// gitWith runs git with env and input in the repository and returns its trimmed output, failing the test when git fails.
func (s *scratch) gitWith(env map[string]string, input []byte, args ...string) string {
	s.t.Helper()
	result, err := archiveRun(s.t.Context(), s.dir, env, time.Minute, input, args...)
	if err != nil {
		s.t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	if result.Code != 0 {
		s.t.Fatalf("git %s exited with %d: %s", strings.Join(args, " "), result.Code, strings.TrimSpace(result.Stderr))
	}
	return strings.TrimSpace(result.Stdout)
}

// commit records a commit with message on parent (a root commit when parent is empty), dated ago before now, and returns its name.
func (s *scratch) commit(message, parent string, ago time.Duration) string {
	s.t.Helper()
	env := maps.Clone(s.env)
	stamp := fmt.Sprintf("%d +0000", time.Now().Add(-ago).Unix())
	env["GIT_AUTHOR_DATE"], env["GIT_COMMITTER_DATE"] = stamp, stamp
	args := []string{"commit-tree", s.tree}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	return s.gitWith(env, []byte(message+"\n"), args...)
}

// point sets ref to commit.
func (s *scratch) point(ref, commit string) {
	s.t.Helper()
	s.git("update-ref", ref, commit)
}

// exists reports whether ref is in the repository.
func (s *scratch) exists(ref string) bool {
	s.t.Helper()
	result, err := run(s.t.Context(), s.dir, s.env, time.Minute, "rev-parse", "--verify", "--quiet", ref)
	if err != nil {
		s.t.Fatalf("git rev-parse %s: %v", ref, err)
	}
	return result.Code == 0
}

// branches asserts which of the named branches the repository still has.
func (s *scratch) branches(kept, gone []string) {
	s.t.Helper()
	for _, branch := range kept {
		if !s.exists("refs/heads/" + branch) {
			s.t.Errorf("branch %s was deleted, want it kept", branch)
		}
	}
	for _, branch := range gone {
		if s.exists("refs/heads/" + branch) {
			s.t.Errorf("branch %s was kept, want it deleted", branch)
		}
	}
}

// archive records a worktree archive of parent for branch, created ago before now, under the archive ref for name.
func (s *scratch) archive(name, branch, parent string, ago time.Duration) string {
	s.t.Helper()
	created := time.Now().Add(-ago)
	body, err := json.MarshalIndent(ArchiveMeta{Version: 1, Name: name, Path: filepath.Join(s.dir, ".worktrees", name), RepoRoot: s.dir,
		Branch: branch, Head: parent, Created: created.Unix(), Reason: "subagent finished", Skipped: []Skipped{}}, "", " ")
	if err != nil {
		s.t.Fatal(err)
	}
	env := maps.Clone(s.env)
	stamp := fmt.Sprintf("%d +0000", created.Unix())
	env["GIT_AUTHOR_DATE"], env["GIT_COMMITTER_DATE"] = stamp, stamp
	sha := s.gitWith(env, []byte(archiveSubject+name+"\n\n"+string(body)+"\n"), "commit-tree", s.tree, "-p", parent)
	ref := ArchivePrefix + name
	s.point(ref, sha)
	return ref
}

// TestOrphanSweepKeepsUnmergedSubagentBranches verifies that a subagent branch whose commits exist nowhere else outlives the sweep
// however old its commits are, while a merged one is deleted.
func TestOrphanSweepKeepsUnmergedSubagentBranches(t *testing.T) {
	s := newScratch(t)
	base := s.commit("base", "", 72*time.Hour)
	unmerged := s.commit("work the parent has not merged", base, 48*time.Hour)
	merged := s.commit("work the parent merged", base, 48*time.Hour)
	s.point("refs/heads/main", s.commit("merge", merged, 47*time.Hour))
	s.point("refs/heads/icebath-subagent/subagent-a", unmerged)
	s.point("refs/heads/icebath-subagent/subagent-b", merged)
	orphanBranches(s.dir, nil)
	s.branches([]string{"main", "icebath-subagent/subagent-a"}, []string{"icebath-subagent/subagent-b"})
}

// TestOrphanSweepKeepsUserNamedWorktreeBranches verifies that branches of worktrees the user named, such as icebath/wt-login, are
// never pruned, pushed or not.
func TestOrphanSweepKeepsUserNamedWorktreeBranches(t *testing.T) {
	s := newScratch(t)
	base := s.commit("base", "", 72*time.Hour)
	s.point("refs/heads/main", base)
	s.point("refs/remotes/origin/main", base)
	s.point("refs/heads/icebath/wt-login", s.commit("unpushed login work", base, 48*time.Hour))
	s.point("refs/heads/icebath-wt-login", s.commit("unpushed work on a branch the user made", base, 48*time.Hour))
	pushed := s.commit("pushed work", base, 48*time.Hour)
	s.point("refs/heads/icebath/wt-pushed", pushed)
	s.point("refs/remotes/origin/icebath/wt-pushed", pushed)
	orphanBranches(s.dir, nil)
	s.branches([]string{"icebath/wt-login", "icebath-wt-login", "icebath/wt-pushed"}, nil)
}

// TestOrphanSweepPrunesOnlyBranchesWhoseCommitsAreKept verifies the reachability rule for every pruned prefix: a branch goes only when
// a user branch (main, which HEAD is on, among them), a remote-tracking branch or a tag keeps its commits, never when only another
// icebath branch does, and never while it is checked out or protected.
func TestOrphanSweepPrunesOnlyBranchesWhoseCommitsAreKept(t *testing.T) {
	s := newScratch(t)
	base := s.commit("base", "", 72*time.Hour)
	inMain := s.commit("merged pull request", base, 48*time.Hour)
	s.point("refs/heads/main", s.commit("main after the merge", inMain, 47*time.Hour))
	s.point("refs/remotes/origin/main", base)
	var kept, gone []string
	branch := func(name, commit string, keep bool) {
		s.point("refs/heads/"+name, commit)
		if keep {
			kept = append(kept, name)
		} else {
			gone = append(gone, name)
		}
	}
	branch("icebath/icebath-1a2b3c4d", s.commit("unpushed worktree work", base, 48*time.Hour), true)
	pushed := s.commit("pushed worktree work", base, 48*time.Hour)
	s.point("refs/remotes/origin/icebath/icebath-5e6f7a8b", pushed)
	branch("icebath/icebath-5e6f7a8b", pushed, false)
	branch("pr-7", inMain, false)
	branch("pr-8", s.commit("unmerged pull request", base, 48*time.Hour), true)
	tagged := s.commit("tagged pull request", base, 48*time.Hour)
	s.point("refs/tags/v1", tagged)
	branch("pr-9", tagged, false)
	// Windows file names cannot hold |, so a branch named with one only exists on other systems.
	if runtime.GOOS != "windows" {
		branch("pr-10|fix", inMain, false)
		branch("pr-11|fix", s.commit("unmerged pull request with a bar in its name", base, 48*time.Hour), true)
	}
	inFeature := s.commit("subagent work merged into a user branch", base, 48*time.Hour)
	s.point("refs/heads/feature", s.commit("feature after the merge", inFeature, 47*time.Hour))
	branch("icebath-subagent/subagent-c", inFeature, false)
	inReview := s.commit("subagent work merged only into another icebath branch", base, 48*time.Hour)
	branch("icebath/review", s.commit("review after the merge", inReview, 47*time.Hour), true)
	branch("icebath-subagent/subagent-d", inReview, true)
	branch("icebath-subagent/subagent-e", inMain, true)
	branch("icebath-subagent/subagent-f", inMain, true)
	s.git("worktree", "add", "--quiet", filepath.Join(t.TempDir(), "subagent-f"), "icebath-subagent/subagent-f")
	orphanBranches(s.dir, map[string]bool{"icebath-subagent/subagent-e": true})
	s.branches(append(kept, "main", "feature"), gone)
}

// TestArchiveKeepsTheOnlyCopyOfABranch verifies that a branch whose commits only an archive ref also holds survives the sweep, and
// that its archive outlives its retention while archives of gone or merged branches expire.
func TestArchiveKeepsTheOnlyCopyOfABranch(t *testing.T) {
	s := newScratch(t)
	base := s.commit("base", "", 90*24*time.Hour)
	done := s.commit("merged subagent work", base, 60*24*time.Hour)
	s.point("refs/heads/main", s.commit("main after the merge", done, 59*24*time.Hour))
	only := s.commit("subagent work only the archive also holds", base, 48*time.Hour)
	s.point("refs/heads/icebath-subagent/subagent-z", only)
	s.point("refs/heads/icebath-subagent/subagent-done", done)
	sole := s.archive("subagent-z", "icebath-subagent/subagent-z", only, 40*24*time.Hour)
	merged := s.archive("subagent-done", "icebath-subagent/subagent-done", done, 40*24*time.Hour)
	vanished := s.archive("subagent-gone", "icebath-subagent/subagent-gone", base, 40*24*time.Hour)
	fresh := s.archive("subagent-new", "icebath-subagent/subagent-gone", base, time.Hour)
	listed, err := Expire(s.dir, 30, true)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{merged, vanished}
	if slices.Sort(listed); !slices.Equal(listed, want) {
		t.Fatalf("Expire(dry run) = %v, want %v", listed, want)
	}
	for _, ref := range []string{sole, merged, vanished, fresh} {
		if !s.exists(ref) {
			t.Fatalf("Expire(dry run) deleted %s", ref)
		}
	}
	expired, err := Expire(s.dir, 30, false)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Sort(expired); !slices.Equal(expired, want) {
		t.Fatalf("Expire() = %v, want %v", expired, want)
	}
	orphanBranches(s.dir, nil)
	s.branches([]string{"icebath-subagent/subagent-z"}, []string{"icebath-subagent/subagent-done"})
	if expired, err := Expire(s.dir, 30, false); err != nil || len(expired) != 0 {
		t.Fatalf("Expire() after the sweep = %v, %v, want nothing deleted", expired, err)
	}
	for ref, want := range map[string]bool{sole: true, fresh: true, merged: false, vanished: false} {
		if got := s.exists(ref); got != want {
			t.Errorf("archive %s exists = %v, want %v", ref, got, want)
		}
	}
}

// TestMergedRequestCarriesOnlyItsCommits verifies that a merged pull request counts for HEAD only when its head commit is HEAD or
// descends from it, so commits made after the merge are never taken as merged.
func TestMergedRequestCarriesOnlyItsCommits(t *testing.T) {
	s := newScratch(t)
	base := s.commit("base", "", 72*time.Hour)
	reviewed := s.commit("reviewed work", base, 48*time.Hour)
	later := s.commit("work after the merge", reviewed, 24*time.Hour)
	missing := strings.Repeat("0", len(base))
	for _, c := range []struct {
		what string
		head string
		tips []string
		want bool
	}{
		{"head is the merged head", reviewed, []string{reviewed}, true},
		{"head is behind the merged head", base, []string{later}, true},
		{"head is past the merged head", later, []string{reviewed}, false},
		{"one of several merged heads carries head", reviewed, []string{missing, base, later}, true},
		{"merged head is not in the repository", reviewed, []string{missing}, false},
		{"merged head is not an object name", reviewed, []string{"--output=" + filepath.Join(t.TempDir(), "x")}, false},
		{"no merged request", reviewed, nil, false},
	} {
		if got := carried(t.Context(), s.dir, c.head, c.tips, time.Minute); got != c.want {
			t.Errorf("%s: carried() = %v, want %v", c.what, got, c.want)
		}
	}
}

// TestHEADKeepsNoCommitsByItself verifies that where HEAD points never counts as a ref that keeps commits: a branch whose commit is
// checked out detached, or that only the claimed branch HEAD is on holds, survives the sweep, and the archive of a branch survives
// its retention while HEAD is on that branch or detached at its tip.
func TestHEADKeepsNoCommitsByItself(t *testing.T) {
	t.Run("detached at the branch tip", func(t *testing.T) {
		s := newScratch(t)
		base := s.commit("base", "", 90*24*time.Hour)
		s.point("refs/heads/main", base)
		work := s.commit("subagent work checked out detached for review", base, 48*time.Hour)
		s.point("refs/heads/icebath-subagent/subagent-d", work)
		ref := s.archive("subagent-d", "icebath-subagent/subagent-d", work, 40*24*time.Hour)
		s.git("update-ref", "--no-deref", "HEAD", work)
		orphanBranches(s.dir, nil)
		s.branches([]string{"icebath-subagent/subagent-d"}, nil)
		if expired, err := Expire(s.dir, 30, false); err != nil || len(expired) != 0 {
			t.Fatalf("Expire() = %v, %v, want nothing deleted", expired, err)
		}
		if !s.exists(ref) {
			t.Errorf("archive %s was deleted, want it kept", ref)
		}
	})
	t.Run("on a claimed branch", func(t *testing.T) {
		s := newScratch(t)
		base := s.commit("base", "", 72*time.Hour)
		s.point("refs/heads/main", base)
		reviewed := s.commit("subagent work merged only into the claimed branch HEAD is on", base, 48*time.Hour)
		s.point("refs/heads/icebath/review", s.commit("review after the merge", reviewed, 47*time.Hour))
		s.point("refs/heads/icebath-subagent/subagent-r", reviewed)
		s.git("symbolic-ref", "HEAD", "refs/heads/icebath/review")
		orphanBranches(s.dir, nil)
		s.branches([]string{"main", "icebath/review", "icebath-subagent/subagent-r"}, nil)
	})
	t.Run("on the archived branch", func(t *testing.T) {
		s := newScratch(t)
		base := s.commit("base", "", 90*24*time.Hour)
		s.point("refs/heads/main", base)
		work := s.commit("subagent work checked out in the main checkout", base, 48*time.Hour)
		s.point("refs/heads/icebath-subagent/subagent-h", work)
		ref := s.archive("subagent-h", "icebath-subagent/subagent-h", work, 40*24*time.Hour)
		s.git("symbolic-ref", "HEAD", "refs/heads/icebath-subagent/subagent-h")
		if expired, err := Expire(s.dir, 30, false); err != nil || len(expired) != 0 {
			t.Fatalf("Expire() = %v, %v, want nothing deleted", expired, err)
		}
		if !s.exists(ref) {
			t.Errorf("archive %s was deleted, want it kept", ref)
		}
	})
}

// TestLocalTrunkSkipsClaimedBranches verifies that in a repository without remotes, a main checkout on a claimed branch is no trunk,
// so commits only that branch holds count as unpushed and unmerged, while a main checkout on a user branch is the trunk.
func TestLocalTrunkSkipsClaimedBranches(t *testing.T) {
	s := newScratch(t)
	work := s.commit("work only a claimed branch holds", "", 48*time.Hour)
	s.point("refs/heads/icebath/review", work)
	s.git("symbolic-ref", "HEAD", "refs/heads/icebath/review")
	tree := filepath.Join(t.TempDir(), "icebath-1a2b3c4d")
	s.git("worktree", "add", "--quiet", "-b", "icebath/icebath-1a2b3c4d", tree, work)
	if !Unpushed(tree, time.Minute) {
		t.Error("Unpushed() = false with the main checkout on a claimed branch, want true")
	}
	if allMerged(t.Context(), tree, time.Minute, 20, nil) {
		t.Error("allMerged() = true with the main checkout on a claimed branch, want false")
	}
	s.point("refs/heads/feature", work)
	s.git("symbolic-ref", "HEAD", "refs/heads/feature")
	if Unpushed(tree, time.Minute) {
		t.Error("Unpushed() = true with the main checkout on a user branch that holds the work, want false")
	}
	if !allMerged(t.Context(), tree, time.Minute, 20, nil) {
		t.Error("allMerged() = false with the main checkout on a user branch that holds the work, want true")
	}
}

// TestBranchNamesSurviveSameNamedTags verifies that a branch sharing its name with a tag is read by its own name everywhere: as the
// current branch, in an archive's metadata, and in the branch audit, which keeps protected branches and deletes merged ones by name.
func TestBranchNamesSurviveSameNamedTags(t *testing.T) {
	s := newScratch(t)
	base := s.commit("base", "", 72*time.Hour)
	released := s.commit("released work", base, 48*time.Hour)
	s.point("refs/heads/main", s.commit("main after the release", released, 47*time.Hour))
	s.point("refs/tags/main", base)
	s.point("refs/heads/release", released)
	s.point("refs/tags/release", s.commit("tagged work on no branch", base, 46*time.Hour))
	tree := filepath.Join(t.TempDir(), "release")
	s.git("worktree", "add", "--quiet", tree, "release")
	if got := currentBranch(t.Context(), tree, time.Minute); got != "release" {
		t.Errorf("currentBranch() = %q, want release", got)
	}
	archive, err := Snapshot(s.dir, tree, "release review", 0)
	if err != nil {
		t.Fatal(err)
	}
	if archive.Meta.Branch != "release" {
		t.Errorf("Snapshot() recorded branch %q, want release", archive.Meta.Branch)
	}
	s.git("worktree", "remove", "--force", tree)
	records, err := (&Worktrees{}).Branches(t.Context(), nil, s.dir, false)
	if err != nil {
		t.Fatal(err)
	}
	verdicts := map[string]string{}
	for _, record := range records {
		verdicts[record.Name] = record.Verdict + ": " + record.Reason
	}
	want := map[string]string{"main": "keep: protected or checked out", "release": "delete: fully merged into main"}
	if !maps.Equal(verdicts, want) {
		t.Fatalf("Branches() = %v, want %v", verdicts, want)
	}
	ReclaimBranches(s.dir, false, records)
	s.branches([]string{"main"}, []string{"release"})
	for _, tag := range []string{"refs/tags/main", "refs/tags/release"} {
		if !s.exists(tag) {
			t.Errorf("tag %s was deleted, want it kept", tag)
		}
	}
}

// TestUnpushedIgnoresAFileNamedHEAD verifies that an untracked file named HEAD in the worktree root does not break Unpushed or allMerged.
func TestUnpushedIgnoresAFileNamedHEAD(t *testing.T) {
	s := newScratch(t)
	base := s.commit("base", "", 48*time.Hour)
	s.point("refs/heads/main", base)
	s.point("refs/remotes/origin/main", base)

	tree := filepath.Join(t.TempDir(), "head-file")
	s.git("worktree", "add", "--quiet", "--detach", tree, "refs/remotes/origin/main")
	if err := os.WriteFile(filepath.Join(tree, "HEAD"), []byte("not a git ref\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if Unpushed(tree, time.Minute) {
		t.Error("Unpushed() = true with file named HEAD in root, want false")
	}
	if !allMerged(t.Context(), tree, time.Minute, 20, nil) {
		t.Error("allMerged() = false with file named HEAD in root, want true")
	}
}
