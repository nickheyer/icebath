package relay

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	botsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Sets up a relay over the default profile's session store in a temporary directory and returns both.
func chatRelay(t *testing.T) (*Relay, sessions.Store) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	stores := sessions.New(cfg, nil)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&stores.Registry, cfg)
	points := hooks.New(cfg)
	shells := terminal.New(cfg, points)
	toolset := tools.New(cfg, points)
	host := runner.New(cfg, &toolset.Registry, &stores.Registry, shells)
	t.Cleanup(func() {
		host.Close()
		shells.Close()
		stores.Close()
		cfg.Close()
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	store, err := host.Store(cfg.In("default"))
	if err != nil {
		t.Fatal(err)
	}
	return New(cfg, nil, nil, host, nil, &stores.Registry, nil), store
}

// Reports whether the session has the Bot Session setting enabled.
func isMarked(session *sessionsv1.Session) bool {
	overrides := sessions.OverridesOf(session)
	return overrides != nil && overrides.Values[botsconfig.Chat] == true
}

// Verifies that Chat creates and finds the Bot Session by title, and Fresh archives and unmarks it so a new session can be created.
func TestFreshPutsTheBotSessionAside(t *testing.T) {
	r, store := chatRelay(t)
	ctx := t.Context()
	if none, err := r.Chat(ctx, "default", false); err != nil || none != nil {
		t.Fatalf("Bot Session before creation: %v, %v, want nil", none, err)
	}
	first, err := r.Chat(ctx, "default", true)
	if err != nil {
		t.Fatal(err)
	}
	if first.GetTitle() != sessions.BotChat || !first.GetHidden() || first.GetArchived() || !isMarked(first) || first.GetSource() != Source {
		t.Fatalf("created Bot Session: %v, want titled, hidden, marked, and source %s", first, Source)
	}
	if again, err := r.Chat(ctx, "default", false); err != nil || again.GetId() != first.GetId() {
		t.Fatalf("Bot Session lookup: %v, %v, want %s", again.GetId(), err, first.GetId())
	}
	if existed, err := r.Fresh(ctx, "default"); err != nil || !existed {
		t.Fatalf("Fresh: %t, %v", existed, err)
	}
	old, err := store.Get(ctx, first.GetId())
	if err != nil || !old.GetArchived() || old.GetAutoArchived() || isMarked(old) {
		t.Fatalf("archived Bot Session: %v, %v, want manually archived and unmarked", old, err)
	}
	if none, err := r.Chat(ctx, "default", false); err != nil || none != nil {
		t.Fatalf("Bot Session after Fresh: %v, %v, want nil", none, err)
	}
	if existed, err := r.Fresh(ctx, "default"); err != nil || existed {
		t.Fatalf("second Fresh: %t, %v, want false", existed, err)
	}
	second, err := r.Chat(ctx, "default", true)
	if err != nil || second.GetId() == first.GetId() || second.GetTitle() != sessions.BotChat {
		t.Fatalf("next Bot Session: %v, %v, want a new session titled %q", second, err, sessions.BotChat)
	}
	if old, err = store.Get(ctx, first.GetId()); err != nil || old.GetTitle() != "" || old.GetTitleSource() != "" {
		t.Fatalf("previous Bot Session after replacement: %v, %v, want untitled", old, err)
	}
}

// Verifies that Chat adopts an existing session with the Bot Session title, hiding, unarchiving, and marking it.
func TestChatTakesUpATitledSession(t *testing.T) {
	r, store := chatRelay(t)
	ctx := t.Context()
	made, err := store.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "cli", Title: sessions.BotChat, TitleSource: sessions.TitleUser})
	if err != nil {
		t.Fatal(err)
	}
	found, err := r.Chat(ctx, "default", false)
	if err != nil || found.GetId() != made.GetId() || !found.GetHidden() || !isMarked(found) {
		t.Fatalf("adopted titled session: %v, %v, want %s hidden and marked", found, err, made.GetId())
	}
	if _, err := store.Mark(ctx, &sessionsv1.MarkRequest{Id: made.GetId(), Archived: new(true), Hidden: new(false), Profile: "default"}); err != nil {
		t.Fatal(err)
	}
	archived, err := store.Get(ctx, made.GetId())
	if err != nil || !archived.GetArchived() {
		t.Fatalf("archived session: %v, %v", archived, err)
	}
	back, err := r.marked(ctx, store, archived)
	if err != nil || back.GetArchived() || !back.GetHidden() || !isMarked(back) {
		t.Fatalf("restored Bot Session: %v, %v, want unarchived, hidden, and marked", back, err)
	}
}
