package worktrees

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestTreesAreKeptForTheInputsOfTheirSessions verifies that trees are retained for pending, running, or interrupted ledger inputs
// and (when pendingOnly is false) resumable sessions with messages.
func TestTreesAreKeptForTheInputsOfTheirSessions(t *testing.T) {
	dir := t.TempDir()
	cfg := config.New(dir)
	host := sessions.New(cfg, nil)
	self, err := running.Join(dir, running.Process{Purpose: running.AsEmbedded})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { self.Close() })
	host.Running(self)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&host.Registry, cfg)
	cfg.Register(config.Sections{{Key: toolsconfig.Key, Title: "Tools"}})
	w := New(cfg, host, nil)
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := host.Current()
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	tree := filepath.Join(dir, "tree")
	if err := os.MkdirAll(tree, 0o700); err != nil {
		t.Fatal(err)
	}
	kept := func(what string, all, waiting bool) {
		t.Helper()
		if got := w.retained(ctx, tree, false); got != all {
			t.Errorf("%s: retained(false) = %v, want %v", what, got, all)
		}
		if got := w.retained(ctx, tree, true); got != waiting {
			t.Errorf("%s: retained(true) = %v, want %v", what, got, waiting)
		}
	}
	kept("tree with no sessions", false, false)
	idle, err := store.Create(ctx, &sessionsv1.Session{Directory: tree, Profile: "default", Source: "testapp"})
	if err != nil {
		t.Fatal(err)
	}
	working, err := store.Create(ctx, &sessionsv1.Session{Directory: tree, Profile: "default", Source: "testapp"})
	if err != nil {
		t.Fatal(err)
	}
	kept("empty sessions", false, false)
	epoch, live, err := store.Epochs().CurrentEpoch(ctx)
	if err == nil && !live {
		epoch, err = store.Epochs().BeginEpoch(ctx, "worktrees")
	}
	if err != nil {
		t.Fatal(err)
	}
	ledger := store.Ledger()
	row, _, err := ledger.Admit(ctx, authority.Input{Epoch: epoch, Principal: authority.PrincipalLocal.With(host.Key()), Session: working.GetId(),
		Request: "r1", Payload: map[string]any{"text": "work in the tree"}})
	if err != nil {
		t.Fatal(err)
	}
	kept("queued ledger input", true, true)
	claimed, _, err := ledger.Claim(ctx, epoch, working.GetId(), nil, authority.HeadAt(row.ID))
	if err != nil || claimed == nil {
		t.Fatalf("Claim() failed: %v", err)
	}
	kept("claimed ledger input", true, true)
	if _, err := ledger.MarkUnknown(ctx, claimed.Fence(), row.ID, nil); err != nil {
		t.Fatal(err)
	}
	kept("interrupted ledger input", true, true)
	if _, err := ledger.ResolveUnknown(ctx, epoch, row.ID, claimed.Generation, "", nil); err != nil {
		t.Fatal(err)
	}
	kept("resolved ledger input", false, false)
	// A session with messages is resumable and retains the tree unless pendingOnly is true.
	if err := store.Own(ctx, idle.GetId()); err != nil {
		t.Fatal(err)
	}
	if err := store.Append(ctx, idle.GetId(), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	kept("session with messages", true, false)
}

// TestUnreadableStoreKeepsWorktree verifies that an unavailable session store causes retention and lock checks to fail closed.
func TestUnreadableStoreKeepsWorktree(t *testing.T) {
	dir := t.TempDir()
	cfg := config.New(dir)
	host := sessions.New(cfg, nil)
	cfg.Register(config.Sections{{Key: toolsconfig.Key, Title: "Tools"}})
	w := New(cfg, host, nil)
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	s := newScratch(t)
	base := s.commit("base", "", 48*time.Hour)
	s.point("refs/heads/main", base)
	tree := filepath.Join(s.dir, ".worktrees", "unreadable")
	s.git("worktree", "add", "--quiet", "-b", "icebath/unreadable", tree, base)

	ctx := t.Context()
	if !w.retained(ctx, tree, false) {
		t.Error("retained(false) = false with unavailable store, want true")
	}
	if !w.retained(ctx, tree, true) {
		t.Error("retained(true) = false with unavailable store, want true")
	}
	if got := w.pinned(ctx, tree); got != "unreadable" {
		t.Errorf("pinned() = %q with unavailable store, want unreadable", got)
	}
	if got := w.lockState(ctx, s.dir, tree, 5*time.Second); got != "live" {
		t.Errorf("lockState() = %q with unavailable store, want live", got)
	}
}
