package relay

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	botsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// chatRelay sets up a relay over the session store of the profile default in a test folder, the way icebath sets them up, and returns it
// with that store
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

// isMarked reports whether the session carries the Bot Session mark among its own settings
func isMarked(session *sessionsv1.Session) bool {
	overrides := sessions.OverridesOf(session)
	return overrides != nil && overrides.Values[botsconfig.Chat] == true
}

// Chat makes the Bot Session when asked and finds it again by its title, hidden and marked. Fresh puts it aside as a deliberate archive:
// the mark comes off and the session is archived, not by the idle sweep, so the lookup no longer finds it, a second Fresh finds nothing
// to put aside, and the next Bot Session made takes the title from it
func TestFreshPutsTheBotSessionAside(t *testing.T) {
	r, store := chatRelay(t)
	ctx := t.Context()
	if none, err := r.Chat(ctx, "default", false); err != nil || none != nil {
		t.Fatalf("the Bot Session before one was made: %v, %v, want none", none, err)
	}
	first, err := r.Chat(ctx, "default", true)
	if err != nil {
		t.Fatal(err)
	}
	if first.GetTitle() != sessions.BotChat || !first.GetHidden() || first.GetArchived() || !isMarked(first) || first.GetSource() != Source {
		t.Fatalf("the Bot Session made: %v, want it titled, hidden, marked and of the source %s", first, Source)
	}
	if again, err := r.Chat(ctx, "default", false); err != nil || again.GetId() != first.GetId() {
		t.Fatalf("the Bot Session found again: %v, %v, want %s", again.GetId(), err, first.GetId())
	}
	if existed, err := r.Fresh(ctx, "default"); err != nil || !existed {
		t.Fatalf("Fresh: %t, %v", existed, err)
	}
	old, err := store.Get(ctx, first.GetId())
	if err != nil || !old.GetArchived() || old.GetAutoArchived() || isMarked(old) {
		t.Fatalf("the Bot Session put aside: %v, %v, want it archived on purpose and unmarked", old, err)
	}
	if none, err := r.Chat(ctx, "default", false); err != nil || none != nil {
		t.Fatalf("the Bot Session after Fresh: %v, %v, want none", none, err)
	}
	if existed, err := r.Fresh(ctx, "default"); err != nil || existed {
		t.Fatalf("a second Fresh: %t, %v, want nothing put aside", existed, err)
	}
	second, err := r.Chat(ctx, "default", true)
	if err != nil || second.GetId() == first.GetId() || second.GetTitle() != sessions.BotChat {
		t.Fatalf("the next Bot Session: %v, %v, want a new one titled %q", second, err, sessions.BotChat)
	}
	if old, err = store.Get(ctx, first.GetId()); err != nil || old.GetTitle() != "" || old.GetTitleSource() != "" {
		t.Fatalf("the Bot Session put aside once the next was made: %v, %v, want it untitled", old, err)
	}
}

// A session a user titled like a Bot Session is taken up as the bot's: Chat hides and marks it. An archived one that reaches the relay,
// which the lookup gives only for an archive of the idle sweep, comes back from the archive, hidden and marked, as the bot's conversation
// goes on in it
func TestChatTakesUpATitledSession(t *testing.T) {
	r, store := chatRelay(t)
	ctx := t.Context()
	made, err := store.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "cli", Title: sessions.BotChat, TitleSource: sessions.TitleUser})
	if err != nil {
		t.Fatal(err)
	}
	found, err := r.Chat(ctx, "default", false)
	if err != nil || found.GetId() != made.GetId() || !found.GetHidden() || !isMarked(found) {
		t.Fatalf("the titled session taken up: %v, %v, want %s hidden and marked", found, err, made.GetId())
	}
	if _, err := store.Mark(ctx, &sessionsv1.MarkRequest{Id: made.GetId(), Archived: new(true), Hidden: new(false), Profile: "default"}); err != nil {
		t.Fatal(err)
	}
	archived, err := store.Get(ctx, made.GetId())
	if err != nil || !archived.GetArchived() {
		t.Fatalf("the archive: %v, %v", archived, err)
	}
	back, err := r.marked(ctx, store, archived)
	if err != nil || back.GetArchived() || !back.GetHidden() || !isMarked(back) {
		t.Fatalf("an archived Bot Session taken up: %v, %v, want it out of the archive, hidden and marked", back, err)
	}
}
