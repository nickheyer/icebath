package server

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	localconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/local/config"
	localterminal "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/local/terminal"
	"github.com/lotekrelay/icebath/v2/internal/projects"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	worktreesconfig "github.com/lotekrelay/icebath/v2/internal/worktrees/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	worktreesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/worktrees/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/worktrees/v1/worktreesv1connect"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// harness is a WorktreeService on the sessions, worktrees, projects and command hosts of a fresh settings folder, reached the way a
// client on the server's computer reaches it.
type harness struct {
	cfg    *config.Config
	stores *sessions.Sessions
	verbs  *Verbs
	client worktreesv1connect.WorktreeServiceClient
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	points := hooks.New(cfg)
	stores := sessions.New(cfg, points)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&stores.Registry, cfg)
	host := terminal.New(cfg, points)
	localconfig.Register(cfg)
	localterminal.Register(&host.Registry, nil, nil)
	toolsconfig.Register(cfg, nil, nil, nil)
	trees := worktrees.New(cfg, stores, host)
	folders := projects.New(cfg, stores, host)
	srv := server.New(cfg)
	verbs := Register(&srv.Registry, cfg, trees, &stores.Registry, folders)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(worktreesconfig.Sync, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = host.Close()
		_ = stores.Close()
		cfg.Close()
	})
	client := worktreesv1connect.NewWorktreeServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))
	return &harness{cfg: cfg, stores: stores, verbs: verbs, client: client}
}

// repository makes a git repository with one commit on main in a new folder.
func repository(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "--quiet", "--initial-branch=main"}, {"commit", "--quiet", "--allow-empty", "-m", "base"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Tester", "GIT_AUTHOR_EMAIL=tester@localhost", "GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=tester@localhost", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	// git names the repository by its real folder, links followed.
	return fsx.Resolved(dir)
}

// session creates a session of the default profile working in dir, recorded as coming from source.
func (h *harness) session(t *testing.T, dir, source string) *sessionsv1.Session {
	t.Helper()
	store, err := h.stores.Of(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	session, err := store.Create(t.Context(), &sessionsv1.Session{Directory: dir, Profile: "default", Source: source})
	if err != nil {
		t.Fatal(err)
	}
	return session
}

// TestOpenMovesTheSessionIntoItsOwnWorktree verifies Open makes a worktree from the session's folder, moves the session into it and
// gives it to the session, which Owned then lists.
func TestOpenMovesTheSessionIntoItsOwnWorktree(t *testing.T) {
	h := newHarness(t)
	repo := repository(t)
	session := h.session(t, repo, "testapp")
	opened, err := h.client.Open(t.Context(), &worktreesv1.OpenRequest{SessionId: session.GetId(), Name: "topic"})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	path := opened.GetTree().GetPath()
	if path != filepath.Join(repo, ".worktrees", "topic") || opened.GetTree().GetBranch() != "icebath/topic" || !fsx.IsDir(path) {
		t.Fatalf("Open() tree = %v, want the worktree topic of %s on icebath/topic", opened.GetTree(), repo)
	}
	store, err := h.stores.Of(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	moved, err := store.Get(t.Context(), session.GetId())
	if err != nil || moved.GetDirectory() != path {
		t.Fatalf("session folder after Open() = (%q, %v), want %s", moved.GetDirectory(), err, path)
	}
	owned, err := h.client.Owned(t.Context(), &worktreesv1.OwnedRequest{SessionId: session.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	if trees := owned.GetTrees(); len(trees) != 1 || trees[0].GetTree().GetPath() != path || !trees[0].GetPresent() || trees[0].GetStarted() {
		t.Fatalf("Owned() = %v, want the present worktree the session made later", trees)
	}
}

// TestOpenSettlesTheTreeWhenTheMoveFails verifies a worktree made for a session that cannot move into it is removed again and the call
// says so.
func TestOpenSettlesTheTreeWhenTheMoveFails(t *testing.T) {
	h := newHarness(t)
	repo := repository(t)
	session := h.session(t, repo, sessions.SourceSubagent)
	_, err := h.client.Open(t.Context(), &worktreesv1.OpenRequest{SessionId: session.GetId(), Name: "stuck"})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "removed again") {
		t.Fatalf("Open() error = %v, want FailedPrecondition saying the worktree was removed again", err)
	}
	if fsx.Lexists(filepath.Join(repo, ".worktrees", "stuck")) {
		t.Error("Open() left the worktree the session could not move into")
	}
}

// TestFinishOverTheService verifies Finish keeps a worktree with uncommitted changes pending, settles it by the choice given for its path,
// and that Settle and Finish refuse a choice they do not know.
func TestFinishOverTheService(t *testing.T) {
	h := newHarness(t)
	repo := repository(t)
	session := h.session(t, repo, "testapp")
	opened, err := h.client.Open(t.Context(), &worktreesv1.OpenRequest{SessionId: session.GetId(), Name: "work"})
	if err != nil {
		t.Fatal(err)
	}
	path := opened.GetTree().GetPath()
	if err := os.WriteFile(filepath.Join(path, "work.txt"), []byte("work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.Settle(t.Context(), &worktreesv1.SettleRequest{Tree: opened.GetTree(), Choice: "merge"}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument {
		t.Fatalf("Settle(merge) error = %v, want InvalidArgument", err)
	}
	if _, err := h.client.Finish(t.Context(), &worktreesv1.FinishRequest{SessionId: session.GetId(), Choice: "merge"}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument {
		t.Fatalf("Finish(merge) error = %v, want InvalidArgument", err)
	}
	finished, err := h.client.Finish(t.Context(), &worktreesv1.FinishRequest{SessionId: session.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	trees := finished.GetTrees()
	if len(trees) != 1 || !trees[0].GetPending() || trees[0].GetTree().GetState() != "dirty" || !fsx.IsDir(path) {
		t.Fatalf("Finish() = %v, want the worktree kept and pending for its uncommitted changes", trees)
	}
	if said := trees[0].GetTree().GetSettled(); said.GetOutcome() != worktrees.OutcomeKept || said.GetReason() != "uncommitted changes" {
		t.Errorf("Finish() settled = %v, want kept for its uncommitted changes", said)
	}
	finished, err = h.client.Finish(t.Context(), &worktreesv1.FinishRequest{SessionId: session.GetId(),
		Choices: map[string]string{path: worktrees.ExitDiscard}})
	if err != nil {
		t.Fatal(err)
	}
	if fsx.IsDir(path) || finished.GetTrees()[0].GetTree().GetSettled().GetOutcome() != worktrees.OutcomeDiscarded {
		t.Fatalf("Finish(discard) = %v, want the worktree discarded", finished.GetTrees())
	}
}

// calling answers Status by running do with the context of the call, which the server counts as one from this computer.
type calling struct {
	worktreesv1connect.UnimplementedWorktreeServiceHandler
	do func(ctx context.Context)
}

func (c calling) Status(ctx context.Context, _ *worktreesv1.StatusRequest) (*worktreesv1.StatusResponse, error) {
	c.do(ctx)
	return &worktreesv1.StatusResponse{}, nil
}

// local runs do with the context of an in-process call, the way a slash command from a client on the server's computer arrives.
func local(t *testing.T, do func(ctx context.Context)) {
	t.Helper()
	services := connect.NewServer()
	worktreesv1connect.RegisterWorktreeServiceHandler(services, calling{do: do})
	client := worktreesv1connect.NewWorktreeServiceClient(connect.NewClient(connectinprocess.New(services)))
	if _, err := client.Status(t.Context(), &worktreesv1.StatusRequest{}); err != nil {
		t.Fatal(err)
	}
}

// TestWorktreeVerbs verifies /worktree reaches the same work: it refuses an unknown verb and a choice it does not know with its usage,
// asks before discarding, makes and lists the session's worktree, and refuses a caller that is not on the server's computer.
func TestWorktreeVerbs(t *testing.T) {
	h := newHarness(t)
	repo := repository(t)
	session := h.session(t, repo, "testapp")
	tree := filepath.Join(repo, ".worktrees", "feature")
	run := func(ctx context.Context, argument, cwd string) (string, error) {
		return slash.Answered(h.verbs.Run(ctx, &slash.Call{SessionID: session.GetId(), Argument: argument, Cwd: cwd, Config: h.cfg}))
	}
	if _, err := run(t.Context(), "list", repo); err == nil {
		t.Error("/worktree from a caller that is not on the server's computer error = nil, want it refused")
	}
	local(t, func(ctx context.Context) {
		if said, _ := run(ctx, "teleport", repo); !strings.Contains(said, "Unknown /worktree command") {
			t.Errorf("/worktree teleport = %q, want the unknown command named", said)
		}
		if said, err := run(ctx, "new feature", repo); err != nil || !strings.Contains(said, tree) {
			t.Errorf("/worktree new feature = (%q, %v), want the session moved into the new worktree", said, err)
			return
		}
		if said, err := run(ctx, "mine", tree); err != nil || !strings.Contains(said, tree) {
			t.Errorf("/worktree mine = (%q, %v), want the session's worktree listed", said, err)
		}
		if said, _ := run(ctx, "finish merge", tree); !strings.Contains(said, "not a choice for a worktree") {
			t.Errorf("/worktree finish merge = %q, want the choice refused", said)
		}
		if said, err := run(ctx, "finish discard", tree); err != nil || !strings.Contains(said, "--yes") || !fsx.IsDir(tree) {
			t.Errorf("/worktree finish discard = (%q, %v), want it to ask for --yes and keep the worktree", said, err)
		}
		if said, err := run(ctx, "finish discard --yes", tree); err != nil || fsx.IsDir(tree) {
			t.Errorf("/worktree finish discard --yes = (%q, %v), want the worktree removed", said, err)
		}
	})
}
