package worktrees

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/git"
)

func requireGitBinary(t *testing.T) {
	t.Helper()
	if !git.Installed(nil) {
		t.Skip("git is not installed")
	}
}

func assertMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err == nil {
		t.Fatalf("%s exists, want it absent", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat %s: %v", path, err)
	}
}

// TestDeepenAndBaseSkipOptionLikeRemotes verifies that a remote name starting with a dash is never passed to git fetch.
func TestDeepenAndBaseSkipOptionLikeRemotes(t *testing.T) {
	requireGitBinary(t)
	ctx := t.Context()

	t.Run("deepen skips shallow repo whose only remote looks like an option", func(t *testing.T) {
		tmp := t.TempDir()
		src := newScratch(t)
		c1 := src.commit("first", "", 48*time.Hour)
		c2 := src.commit("second", c1, 24*time.Hour)
		src.point("refs/heads/main", c2)

		shallow := filepath.Join(tmp, "shallow")
		res, err := run(ctx, tmp, src.env, time.Minute, "clone", "--quiet", "--no-local", "--depth=1", src.dir, shallow)
		if err != nil || res.Code != 0 {
			t.Fatalf("clone --depth=1 failed: err=%v code=%d stderr=%s", err, res.Code, res.Stderr)
		}
		if !Shallow(ctx, shallow, 10*time.Second) {
			t.Fatal("cloned repository is not shallow")
		}
		_ = os.Remove(filepath.Join(shallow, ".git", "FETCH_HEAD"))

		marker := filepath.Join(tmp, "marker")
		cfgPath := filepath.Join(shallow, ".git", "config")
		badRemote := "--upload-pack=touch " + marker
		cfgBody := fmt.Sprintf("[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n[remote %q]\n\turl = %s\n\tfetch = +refs/heads/*:refs/remotes/bad/*\n",
			badRemote, src.dir)
		if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o644); err != nil {
			t.Fatal(err)
		}

		if deepen(shallow, nil, time.Minute) {
			t.Fatal("deepen() = true for option-like remote, want false")
		}
		assertMissing(t, marker)
		assertMissing(t, filepath.Join(shallow, ".git", "FETCH_HEAD"))
	})

	t.Run("base skips option-like branch remote and falls through to origin", func(t *testing.T) {
		tmp := t.TempDir()
		bare := filepath.Join(tmp, "remote.git")
		if err := os.MkdirAll(bare, 0o755); err != nil {
			t.Fatal(err)
		}
		seed := newScratch(t)
		c1 := seed.commit("first", "", 48*time.Hour)
		seed.point("refs/heads/main", c1)
		if res, err := run(ctx, bare, seed.env, time.Minute, "init", "--bare", "--quiet", "--initial-branch=main"); err != nil || res.Code != 0 {
			t.Fatalf("init bare failed: err=%v code=%d stderr=%s", err, res.Code, res.Stderr)
		}
		seed.git("push", "--quiet", bare, "main")

		repoDir := filepath.Join(tmp, "repo")
		if res, err := run(ctx, tmp, seed.env, time.Minute, "clone", "--quiet", bare, repoDir); err != nil || res.Code != 0 {
			t.Fatalf("clone failed: err=%v code=%d stderr=%s", err, res.Code, res.Stderr)
		}
		_ = os.Remove(filepath.Join(repoDir, ".git", "FETCH_HEAD"))
		if res, err := run(ctx, repoDir, seed.env, time.Minute, "checkout", "--quiet", "-b", "work"); err != nil || res.Code != 0 {
			t.Fatalf("checkout work failed: err=%v code=%d stderr=%s", err, res.Code, res.Stderr)
		}
		cfgPath := filepath.Join(repoDir, ".git", "config")
		existing, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		extra := fmt.Sprintf("\n[remote \"--upload-pack=x\"]\n\turl = %s\n\tfetch = +refs/heads/*:refs/remotes/opt/*\n[branch \"work\"]\n\tremote = --upload-pack=x\n\tmerge = refs/heads/main\n", bare)
		if err := os.WriteFile(cfgPath, append(existing, []byte(extra)...), 0o644); err != nil {
			t.Fatal(err)
		}

		// Push a second commit to origin so refreshing origin/main advances it.
		c2 := seed.commit("second", c1, 24*time.Hour)
		seed.point("refs/heads/main", c2)
		seed.git("push", "--quiet", bare, "main")

		ref, label := base(repoDir, nil, time.Minute, 5*time.Minute)
		if ref != "refs/remotes/origin/main" {
			t.Fatalf("base() ref = %q (label %q), want refs/remotes/origin/main", ref, label)
		}
		if !strings.Contains(label, "origin/main") {
			t.Errorf("base() label = %q, want origin/main", label)
		}
		got, ok, err := output(ctx, repoDir, time.Minute, "rev-parse", "refs/remotes/origin/main")
		if err != nil || !ok || got != c2 {
			t.Errorf("refs/remotes/origin/main = (%q, %v, %v), want %s", got, ok, err, c2)
		}
		if _, ok, _ := output(ctx, repoDir, time.Minute, "rev-parse", "--verify", "--quiet", "refs/remotes/opt/main"); ok {
			t.Error("option-like remote was fetched, want no fetch for it")
		}
	})
}

// TestBaseIgnoresConfiguredUploadPack verifies that base refreshes from origin via ls-remote --symref and fetch without running remote.origin.uploadpack.
func TestBaseIgnoresConfiguredUploadPack(t *testing.T) {
	requireGitBinary(t)
	if runtime.GOOS == "windows" {
		t.Skip("marker script requires a POSIX shell")
	}
	ctx := t.Context()
	tmp := t.TempDir()

	bare := filepath.Join(tmp, "remote.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	seed := newScratch(t)
	c1 := seed.commit("first", "", 48*time.Hour)
	c2 := seed.commit("second", c1, 24*time.Hour)
	seed.point("refs/heads/main", c2)
	if res, err := run(ctx, bare, seed.env, time.Minute, "init", "--bare", "--quiet", "--initial-branch=main"); err != nil || res.Code != 0 {
		t.Fatalf("init bare failed: err=%v code=%d stderr=%s", err, res.Code, res.Stderr)
	}
	seed.git("push", "--quiet", bare, "main")

	repo := newScratch(t)
	local := repo.commit("local", "", 72*time.Hour)
	repo.point("refs/heads/main", local)
	repo.git("config", "remote.origin.url", bare)
	repo.git("config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")

	marker := filepath.Join(tmp, "uploadpack-marker")
	scriptPath := filepath.Join(tmp, "uploadpack.sh")
	escaped := strings.ReplaceAll(marker, "'", `'\''`)
	script := fmt.Sprintf("#!/bin/sh\ntouch '%s'\nexec git upload-pack \"$@\"\n", escaped)
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	repo.git("config", "remote.origin.uploadpack", scriptPath)

	// No refs/remotes/origin/HEAD exists, so base must call ls-remote --symref and then fetch.
	ref, label := base(repo.dir, nil, time.Minute, 5*time.Minute)
	if ref != "refs/remotes/origin/main" {
		t.Fatalf("base() ref = %q (label %q), want refs/remotes/origin/main", ref, label)
	}
	if !strings.Contains(label, "fetched just now") {
		t.Errorf("base() label = %q, want fetched just now", label)
	}
	assertMissing(t, marker)
	if got := repo.git("rev-parse", "refs/remotes/origin/main"); got != c2 {
		t.Errorf("refs/remotes/origin/main = %s, want %s", got, c2)
	}
}
