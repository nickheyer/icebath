package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	worktreesconfig "github.com/lotekrelay/icebath/v2/internal/worktrees/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
)

// TestCreateStartsTheSessionInItsOwnWorktree verifies one field of the create request starts a session in its own git worktree that the
// session's data names, that the profile's tools.worktrees.own_tree decides when the field is unset, that false keeps the session in its
// folder, and that asking for one outside a git repository is refused while the setting alone is not.
func TestCreateStartsTheSessionInItsOwnWorktree(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	stores := sessions.New(cfg, nil)
	self, err := running.Join(cfg.Dir(), running.Process{Purpose: running.AsServer})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { self.Close() })
	stores.Running(self)
	sqliteconfig.Register(cfg)
	terminalconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
	sqlitesessions.Register(&stores.Registry, cfg)
	cfg.Register(config.Sections{{Key: toolsconfig.Key, Title: "Tools"}})
	trees := worktrees.New(cfg, stores, nil)
	srv := server.New(cfg)
	Register(srv, cfg, stores, nil, nil, nil, nil, trees)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(worktreesconfig.Sync, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stores.Close()
		cfg.Close()
	})
	repo := t.TempDir()
	for _, args := range [][]string{{"init", "--quiet", "--initial-branch=main"}, {"commit", "--quiet", "--allow-empty", "-m", "base"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Tester", "GIT_AUTHOR_EMAIL=tester@localhost", "GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=tester@localhost", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	repo = fsx.Resolved(repo)
	client := sessionsv1connect.NewSessionServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))
	ctx := t.Context()
	yes, no := true, false

	created, err := client.Create(ctx, &sessionsv1.CreateRequest{Directory: repo, Worktree: &yes, WorktreeName: "feature"})
	if err != nil {
		t.Fatalf("Create(worktree) error = %v", err)
	}
	path := filepath.Join(repo, ".worktrees", "feature")
	tree := created.GetSession().GetWorktree()
	if tree.GetPath() != path || tree.GetBranch() != "icebath/feature" || !tree.GetPresent() || !tree.GetStarted() ||
		created.GetSession().GetDirectory() != path {
		t.Fatalf("Create(worktree) session = %v, want it working in its own worktree %s", created.GetSession(), path)
	}
	got, err := client.Get(ctx, &sessionsv1.GetRequest{Id: created.GetSession().GetId()})
	if err != nil || got.GetSession().GetWorktree().GetPath() != path {
		t.Fatalf("Get() = (%v, %v), want the session's worktree %s", got.GetSession(), err, path)
	}
	plain, err := client.Create(ctx, &sessionsv1.CreateRequest{Directory: repo})
	if err != nil || plain.GetSession().GetWorktree() != nil || plain.GetSession().GetDirectory() != repo {
		t.Fatalf("Create() with own_tree off = (%v, %v), want the session in %s with no worktree", plain.GetSession(), err, repo)
	}
	if err := cfg.Set(worktreesconfig.Own, true); err != nil {
		t.Fatal(err)
	}
	owned, err := client.Create(ctx, &sessionsv1.CreateRequest{Directory: repo})
	if err != nil || owned.GetSession().GetWorktree() == nil {
		t.Fatalf("Create() with own_tree on = (%v, %v), want a worktree of its own", owned.GetSession(), err)
	}
	kept, err := client.Create(ctx, &sessionsv1.CreateRequest{Directory: repo, Worktree: &no})
	if err != nil || kept.GetSession().GetWorktree() != nil {
		t.Fatalf("Create(worktree false) with own_tree on = (%v, %v), want no worktree", kept.GetSession(), err)
	}
	outside := fsx.Resolved(t.TempDir())
	if _, err := client.Create(ctx, &sessionsv1.CreateRequest{Directory: outside, Worktree: &yes}); connect.CodeOf(err) !=
		connect.CodeFailedPrecondition {
		t.Errorf("Create(worktree) outside a repository error = %v, want FailedPrecondition", err)
	}
	if loose, err := client.Create(ctx, &sessionsv1.CreateRequest{Directory: outside}); err != nil || loose.GetSession().GetWorktree() != nil {
		t.Errorf("Create() outside a repository with own_tree on = (%v, %v), want the session without a worktree", loose.GetSession(), err)
	}
}
