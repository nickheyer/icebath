package slash

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

var codeIn = regexp.MustCompile(`code is ([A-Z2-9]{8})\.`)

// setup creates a test slash handler, config, and session factory backed by a temporary store.
func setup(t *testing.T) (commands, *config.Config, func(source string, peer *sessionsv1.Peer) *slash.Call) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: gatewayconfig.Key, Title: "Chat apps"}})
	accessconfig.Register(cfg)
	telegram := gatewayconfig.Platform("telegram")
	cfg.Register(config.Sections{{Key: telegram, Parent: gatewayconfig.Key, Title: "Telegram",
		Settings: access.Settings(telegram, access.Shape{Env: "TELEGRAM", Groups: true})}})
	host := sessions.New(cfg, nil)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&host.Registry, cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})
	store, err := host.Of(cfg)
	if err != nil {
		t.Fatal(err)
	}
	engine := access.New(cfg)
	engine.Listing(func(*config.Config) []access.App {
		return []access.App{{Name: "telegram", Title: "Telegram", On: true}}
	})
	c := commands{config: cfg, access: engine, sessions: &host.Registry}
	return c, cfg, func(source string, peer *sessionsv1.Peer) *slash.Call {
		t.Helper()
		session, err := store.Create(context.Background(), &sessionsv1.Session{Profile: "default", Source: source, Directory: dir, Peer: peer})
		if err != nil {
			t.Fatal(err)
		}
		return &slash.Call{SessionID: session.GetId(), Platform: source, Config: cfg}
	}
}

func run(t *testing.T, c commands, call *slash.Call, argument string) string {
	t.Helper()
	call.Argument = argument
	said, err := c.run(context.Background(), call)
	if err != nil {
		t.Fatalf("/pairing %s: %v", argument, err)
	}
	return said
}

func TestPairingLocal(t *testing.T) {
	c, cfg, session := setup(t)
	ctx := context.Background()
	here := session("tui", nil)
	if said := run(t, c, here, ""); !strings.HasPrefix(said, "No pending requests") {
		t.Fatalf("list output = %q", said)
	}
	stranger := access.Request{Platform: "telegram", Chat: "111", Kind: access.Direct, User: "111", Name: "Ann"}
	given := codeIn.FindStringSubmatch(c.access.Admit(ctx, cfg, stranger).Reply)
	if given == nil {
		t.Fatal("expected pairing code in reply")
	}
	if said := run(t, c, here, "list"); !strings.Contains(said, "Ann (ID: 111) on Telegram (request ") {
		t.Fatalf("list output = %q", said)
	}
	if said := run(t, c, here, "approve "+strings.ToLower(given[1][:4])+" "+given[1][4:]); said != "Ann (ID: 111) can now message on Telegram." {
		t.Fatalf("approve output = %q", said)
	}
	if got := c.access.Admit(ctx, cfg, stranger); got.Verdict != access.Allow {
		t.Fatalf("post-approval verdict = %+v, want Allow", got)
	}
	if said := run(t, c, here, ""); !strings.Contains(said, "Allowed:\n  Ann (ID: 111) on Telegram") {
		t.Fatalf("list output = %q", said)
	}
	// Deny a request by ID prefix, and exercise add/block/unblock/revoke/clear.
	other := access.Request{Platform: "telegram", Chat: "222", Kind: access.Direct, User: "222", Name: "Bo"}
	if got := c.access.Admit(ctx, cfg, other); got.Verdict != access.Pair {
		t.Fatalf("admit verdict = %+v, want Pair", got)
	}
	pending, _ := c.access.Pending(cfg)
	if said := run(t, c, here, "deny "+pending[0].ID[:6]); said != "Denied Bo. They can request a new code later." {
		t.Fatalf("deny output = %q", said)
	}
	if said := run(t, c, here, "add telegram 333 Cy Young"); said != "Cy Young (ID: 333) can now message on Telegram." {
		t.Fatalf("add output = %q", said)
	}
	if said := run(t, c, here, "block telegram 333"); !strings.HasPrefix(said, "Blocked Cy Young (ID: 333)") {
		t.Fatalf("block output = %q", said)
	}
	if said := run(t, c, here, "unblock telegram 333"); !strings.HasPrefix(said, "Unblocked Cy Young (ID: 333).") {
		t.Fatalf("unblock output = %q", said)
	}
	if said := run(t, c, here, "revoke telegram 111"); !strings.HasPrefix(said, "Revoked Ann (ID: 111)") {
		t.Fatalf("revoke output = %q", said)
	}
	if said := run(t, c, here, "clear"); said != "No pending pairing codes." {
		t.Fatalf("clear output = %q", said)
	}
	for _, wrong := range []string{"frobnicate", "revoke telegram", "approve", "list all", "deny nothing", "add nowhere 1"} {
		here.Argument = wrong
		if said, err := c.run(ctx, here); err == nil {
			t.Errorf("/pairing %s unexpectedly succeeded: %q", wrong, said)
		}
	}
}

func TestPairingFromChatApp(t *testing.T) {
	c, cfg, session := setup(t)
	ctx := context.Background()
	if err := cfg.Set(accessconfig.Admins, []string{"telegram:111"}); err != nil {
		t.Fatal(err)
	}
	refused := func(call *slash.Call) {
		t.Helper()
		call.Argument = "add telegram 999"
		if said, err := c.run(ctx, call); err == nil || !strings.Contains(err.Error(), "Only approvers") {
			t.Fatalf("unexpected result: %q, %v", said, err)
		}
	}
	// Reject non-approvers, group chats, other apps, and non-interactive sessions.
	refused(session("telegram", &sessionsv1.Peer{UserId: "222", ChatId: "222", ChatType: access.Direct}))
	refused(session("telegram", &sessionsv1.Peer{UserId: "111", ChatId: "-100200", ChatType: access.Group}))
	refused(session("discord", &sessionsv1.Peer{UserId: "111", ChatId: "111", ChatType: access.Direct}))
	refused(session("cron", nil))
	if approved, _, _ := c.access.People(cfg); len(approved) != 0 {
		t.Fatalf("unexpected approved users: %+v", approved)
	}
	own := session("telegram", &sessionsv1.Peer{UserId: "111", ChatId: "111", ChatType: access.Direct})
	if said := run(t, c, own, "add telegram 999"); said != "999 can now message on Telegram." {
		t.Fatalf("add output = %q", said)
	}
}
