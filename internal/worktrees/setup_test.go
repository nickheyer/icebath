package worktrees

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

func newTestWorktrees(t *testing.T) (*Worktrees, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: toolsconfig.Key, Title: "Tools"}})
	host := sessions.New(cfg, nil)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&host.Registry, cfg)
	w := New(cfg, host, nil)
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	return w, cfg
}

// TestAddContinuesOnAnExistingBranch verifies add checks out an existing branch without resetting it to HEAD.
func TestAddContinuesOnAnExistingBranch(t *testing.T) {
	s := newScratch(t)
	ctx := t.Context()
	base := s.commit("base", "", 48*time.Hour)
	w := s.commit("kept login work", base, 24*time.Hour)
	s.point("refs/heads/main", base)
	s.point("refs/heads/icebath/login", w)

	path := filepath.Join(s.dir, ".worktrees", "login")
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	ref, label, ok := add(s.dir, path, "icebath/login", "HEAD", "", func(string) {})
	if !ok || ref != "refs/heads/icebath/login" || label != "Branch icebath/login, kept from an earlier worktree" {
		t.Fatalf("add() = (%q, %q, %v), want (\"refs/heads/icebath/login\", \"Branch icebath/login, kept from an earlier worktree\", true)", ref, label, ok)
	}
	if got := headOf(ctx, path, time.Minute); got != w {
		t.Errorf("worktree HEAD = %s, want %s", got, w)
	}
	if got := s.git("rev-parse", "refs/heads/icebath/login"); got != w {
		t.Errorf("icebath/login = %s, want %s", got, w)
	}
}

// TestAFailedAddLeavesExistingBranchesAlone verifies a failed add onto a branch checked out elsewhere leaves the branch and other worktree intact.
func TestAFailedAddLeavesExistingBranchesAlone(t *testing.T) {
	s := newScratch(t)
	base := s.commit("base", "", 48*time.Hour)
	w := s.commit("in use work", base, 24*time.Hour)
	s.point("refs/heads/main", base)
	s.point("refs/heads/icebath/login", w)

	other := filepath.Join(t.TempDir(), "existing-login")
	s.git("worktree", "add", "--quiet", other, "icebath/login")

	path := filepath.Join(s.dir, ".worktrees", "login-second")
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := add(s.dir, path, "icebath/login", "HEAD", "", func(string) {}); ok {
		t.Fatal("add() = true when branch is already checked out, want false")
	}
	if got := s.git("rev-parse", "refs/heads/icebath/login"); got != w {
		t.Errorf("icebath/login = %s, want %s", got, w)
	}
	if !fsx.IsDir(other) {
		t.Error("other worktree was removed, want it intact")
	}
	if fsx.Exists(path) {
		t.Error("failed add target path still exists, want it removed")
	}
}

// TestAFailedAddRemovesOnlyWhatItMade verifies add falls back to HEAD when a base ref does not resolve, and cleanupFailedAdd deletes a
// fresh branch only while it still points at its start commit.
func TestAFailedAddRemovesOnlyWhatItMade(t *testing.T) {
	s := newScratch(t)
	ctx := t.Context()
	a := s.commit("commit a", "", 48*time.Hour)
	b := s.commit("commit b", a, 24*time.Hour)
	s.point("refs/heads/main", a)

	path := filepath.Join(s.dir, ".worktrees", "fallback")
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	ref, _, ok := add(s.dir, path, "icebath/fallback", "refs/remotes/origin/missing", "missing", func(string) {})
	if !ok || ref != "HEAD" {
		t.Fatalf("add(missing ref) = (%q, _, %v), want (\"HEAD\", _, true)", ref, ok)
	}
	if got := headOf(ctx, path, time.Minute); got != a {
		t.Errorf("fallback worktree HEAD = %s, want %s", got, a)
	}

	// cleanupFailedAdd keeps a branch that moved past start.
	s.point("refs/heads/icebath/fresh", b)
	p1 := filepath.Join(s.dir, ".worktrees", "tmp-1")
	if err := os.MkdirAll(p1, 0o755); err != nil {
		t.Fatal(err)
	}
	cleanupFailedAdd(s.dir, p1, "icebath/fresh", a)
	s.branches([]string{"icebath/fresh"}, nil)
	if fsx.Exists(p1) {
		t.Error("cleanupFailedAdd did not remove p1")
	}

	// cleanupFailedAdd deletes the branch when it still points at start.
	s.point("refs/heads/icebath/fresh", a)
	p2 := filepath.Join(s.dir, ".worktrees", "tmp-2")
	if err := os.MkdirAll(p2, 0o755); err != nil {
		t.Fatal(err)
	}
	cleanupFailedAdd(s.dir, p2, "icebath/fresh", a)
	s.branches(nil, []string{"icebath/fresh"})

	// Empty fresh name leaves existing branches alone.
	s.point("refs/heads/icebath/fresh", a)
	p3 := filepath.Join(s.dir, ".worktrees", "tmp-3")
	if err := os.MkdirAll(p3, 0o755); err != nil {
		t.Fatal(err)
	}
	cleanupFailedAdd(s.dir, p3, "", a)
	s.branches([]string{"icebath/fresh"}, nil)
}

// TestClaimNeverTakesOverWhatExists verifies claim picks a fresh suffixed folder and branch whenever the base folder or branch is taken.
func TestClaimNeverTakesOverWhatExists(t *testing.T) {
	s := newScratch(t)
	ctx := t.Context()
	base := s.commit("base", "", 48*time.Hour)
	s.point("refs/heads/main", base)

	wtDir := filepath.Join(s.dir, ".worktrees")
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}

	assertEmptyDir := func(t *testing.T, dir string) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", dir, err)
		}
		if len(entries) != 0 {
			t.Fatalf("%s has %d entries, want empty", dir, len(entries))
		}
	}

	// Neither folder nor branch exists: exact name claimed.
	p1, b1, err := claim(ctx, s.dir, "subagent-x", "icebath-subagent/")
	if err != nil {
		t.Fatalf("claim(free) err = %v", err)
	}
	wantPath := filepath.Join(wtDir, "subagent-x")
	if p1 != wantPath || b1 != "icebath-subagent/subagent-x" {
		t.Fatalf("claim(free) = (%q, %q), want (%q, \"icebath-subagent/subagent-x\")", p1, b1, wantPath)
	}
	assertEmptyDir(t, p1)

	// Folder exists: suffixed folder and matching branch.
	p2, b2, err := claim(ctx, s.dir, "subagent-x", "icebath-subagent/")
	if err != nil {
		t.Fatalf("claim(folder taken) err = %v", err)
	}
	base2 := filepath.Base(p2)
	if p2 == p1 || !strings.HasPrefix(base2, "subagent-x-") || b2 != "icebath-subagent/"+base2 {
		t.Fatalf("claim(folder taken) = (%q, %q), want suffixed subagent-x-* and matching branch", p2, b2)
	}
	assertEmptyDir(t, p2)

	// Only branch exists: suffixed folder and matching branch.
	if err := os.Remove(p1); err != nil {
		t.Fatal(err)
	}
	s.point("refs/heads/icebath-subagent/subagent-x", base)
	p3, b3, err := claim(ctx, s.dir, "subagent-x", "icebath-subagent/")
	if err != nil {
		t.Fatalf("claim(branch taken) err = %v", err)
	}
	base3 := filepath.Base(p3)
	if p3 == wantPath || !strings.HasPrefix(base3, "subagent-x-") || b3 != "icebath-subagent/"+base3 {
		t.Fatalf("claim(branch taken) = (%q, %q), want suffixed subagent-x-* and matching branch", p3, b3)
	}
	assertEmptyDir(t, p3)
}

// TestSubagentTreesNeverCollide verifies creating two subagent worktrees with the same ID produces distinct folders and branches without
// disturbing the first tree's files.
func TestSubagentTreesNeverCollide(t *testing.T) {
	s := newScratch(t)
	ctx := t.Context()
	base := s.commit("base", "", 48*time.Hour)
	s.point("refs/heads/main", base)
	w, cfg := newTestWorktrees(t)

	first := w.SubagentFor(ctx, cfg, s.dir, "sa-0-1a2b3c4d")
	if first == nil {
		t.Fatal("first SubagentFor returned nil")
	}
	notePath := filepath.Join(first.Path, "untracked.txt")
	if err := os.WriteFile(notePath, []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	second := w.SubagentFor(ctx, cfg, s.dir, "sa-0-1a2b3c4d")
	if second == nil {
		t.Fatal("second SubagentFor returned nil")
	}
	if first.Path == second.Path {
		t.Errorf("second tree reused path %s", first.Path)
	}
	if first.Branch == second.Branch {
		t.Errorf("second tree reused branch %s", first.Branch)
	}
	data, err := os.ReadFile(notePath)
	if err != nil || string(data) != "keep me\n" {
		t.Fatalf("first tree file = (%q, %v), want \"keep me\\n\"", string(data), err)
	}
}

// TestCreateTakesOverAStaleRegistration verifies Create prunes a stale registration after its folder disappeared and continues on its branch.
func TestCreateTakesOverAStaleRegistration(t *testing.T) {
	s := newScratch(t)
	ctx := t.Context()
	base := s.commit("base", "", 48*time.Hour)
	s.point("refs/heads/main", base)
	w, cfg := newTestWorktrees(t)

	first := w.Create(ctx, cfg, s.dir, Request{Name: "login", Owner: os.Getpid()}, false, func(string) {})
	if first == nil {
		t.Fatal("first Create returned nil")
	}
	s.gitIn(first.Path, "commit", "--allow-empty", "-m", "work on login")
	commitW := headOf(ctx, first.Path, time.Minute)
	if commitW == "" || commitW == base {
		t.Fatalf("commitW = %q, want a new commit beyond %s", commitW, base)
	}
	if err := os.RemoveAll(first.Path); err != nil {
		t.Fatal(err)
	}

	second := w.Create(ctx, cfg, s.dir, Request{Name: "login", Owner: os.Getpid()}, false, func(string) {})
	if second == nil {
		t.Fatal("second Create returned nil")
	}
	if second.Path != first.Path || second.Branch != "icebath/login" {
		t.Fatalf("second Create = (%q, %q), want (%q, \"icebath/login\")", second.Path, second.Branch, first.Path)
	}
	if got := headOf(ctx, second.Path, time.Minute); got != commitW {
		t.Errorf("second worktree HEAD = %s, want %s", got, commitW)
	}
}
