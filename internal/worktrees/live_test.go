package worktrees

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A tree is kept while a session that works in it has an input of the admission ledger that waits, runs or was cut short, read in one
// look for every session there, and, unless only those inputs count, while such a session has messages. A tree no session works in, and
// one whose sessions hold nothing, is not kept
func TestTreesAreKeptForTheInputsOfTheirSessions(t *testing.T) {
	dir := t.TempDir()
	cfg := config.New(dir)
	host := sessions.New(cfg, nil)
	self, err := running.Join(dir, running.Process{Purpose: running.AsCommand})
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
			t.Errorf("%s: the tree is kept %v, want %v", what, got, all)
		}
		if got := w.retained(ctx, tree, true); got != waiting {
			t.Errorf("%s: the tree is kept for waiting inputs %v, want %v", what, got, waiting)
		}
	}
	kept("a tree no session works in", false, false)
	idle, err := store.Create(ctx, &sessionsv1.Session{Directory: tree, Profile: "default", Source: "testapp"})
	if err != nil {
		t.Fatal(err)
	}
	working, err := store.Create(ctx, &sessionsv1.Session{Directory: tree, Profile: "default", Source: "testapp"})
	if err != nil {
		t.Fatal(err)
	}
	kept("sessions that hold nothing", false, false)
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
	kept("an input that waits its turn", true, true)
	claimed, _, err := ledger.Claim(ctx, epoch, working.GetId(), nil, authority.HeadAt(row.ID))
	if err != nil || claimed == nil {
		t.Fatalf("the input was not claimed: %v", err)
	}
	kept("an input whose turn runs", true, true)
	if _, err := ledger.MarkUnknown(ctx, claimed.Fence(), row.ID, nil); err != nil {
		t.Fatal(err)
	}
	kept("an input whose turn was cut short", true, true)
	if _, err := ledger.ResolveUnknown(ctx, epoch, row.ID, claimed.Generation, "", nil); err != nil {
		t.Fatal(err)
	}
	kept("an input whose turn ended", false, false)
	// A session with messages can be resumed, which keeps the tree unless only waiting inputs count
	if err := store.Own(ctx, idle.GetId()); err != nil {
		t.Fatal(err)
	}
	if err := store.Append(ctx, idle.GetId(), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	kept("a session with messages", true, false)
}
