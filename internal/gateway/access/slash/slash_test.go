package slash

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/slash"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

var codeIn = regexp.MustCompile(`code is ([A-Z2-9]{8})\.`)

// The command over a session store of the test's own, the engine it works on, and what makes a session of a source and a peer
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

func TestPairingAtTheTerminal(t *testing.T) {
	c, cfg, session := setup(t)
	ctx := context.Background()
	here := session("tui", nil)
	if said := run(t, c, here, ""); !strings.HasPrefix(said, "Nobody waits") {
		t.Fatalf("list said %q", said)
	}
	stranger := access.Request{Platform: "telegram", Chat: "111", Kind: access.Direct, User: "111", Name: "Ann"}
	given := codeIn.FindStringSubmatch(c.access.Admit(ctx, cfg, stranger).Reply)
	if given == nil {
		t.Fatal("no code was given")
	}
	if said := run(t, c, here, "list"); !strings.Contains(said, "Ann with the id 111 on Telegram, request ") {
		t.Fatalf("list said %q", said)
	}
	if said := run(t, c, here, "approve "+strings.ToLower(given[1][:4])+" "+given[1][4:]); said != "Ann with the id 111 may write on Telegram now." {
		t.Fatalf("approve said %q", said)
	}
	if got := c.access.Admit(ctx, cfg, stranger); got.Verdict != access.Allow {
		t.Fatalf("after the approval: %+v", got)
	}
	if said := run(t, c, here, ""); !strings.Contains(said, "Let in:\n  Ann with the id 111 on Telegram") {
		t.Fatalf("list said %q", said)
	}
	// A request is denied by the start of its id, and people are added, blocked and revoked by app and id
	other := access.Request{Platform: "telegram", Chat: "222", Kind: access.Direct, User: "222", Name: "Bo"}
	if got := c.access.Admit(ctx, cfg, other); got.Verdict != access.Pair {
		t.Fatalf("a stranger got %+v", got)
	}
	pending, _ := c.access.Pending(cfg)
	if said := run(t, c, here, "deny "+pending[0].ID[:6]); said != "Denied Bo. They may ask again later." {
		t.Fatalf("deny said %q", said)
	}
	if said := run(t, c, here, "add telegram 333 Cy Young"); said != "Cy Young with the id 333 may write on Telegram now." {
		t.Fatalf("add said %q", said)
	}
	if said := run(t, c, here, "block telegram 333"); !strings.HasPrefix(said, "Blocked Cy Young with the id 333.") {
		t.Fatalf("block said %q", said)
	}
	if said := run(t, c, here, "unblock telegram 333"); !strings.HasPrefix(said, "Unblocked Cy Young with the id 333.") {
		t.Fatalf("unblock said %q", said)
	}
	if said := run(t, c, here, "revoke telegram 111"); !strings.HasPrefix(said, "Revoked Ann with the id 111.") {
		t.Fatalf("revoke said %q", said)
	}
	if said := run(t, c, here, "clear"); said != "No pairing code waited." {
		t.Fatalf("clear said %q", said)
	}
	for _, wrong := range []string{"frobnicate", "revoke telegram", "approve", "list all", "deny nothing", "add nowhere 1"} {
		here.Argument = wrong
		if said, err := c.run(ctx, here); err == nil {
			t.Errorf("/pairing %s was taken: %q", wrong, said)
		}
	}
}

func TestPairingFromAChatApp(t *testing.T) {
	c, cfg, session := setup(t)
	ctx := context.Background()
	if err := cfg.Set(accessconfig.Admins, []string{"telegram:111"}); err != nil {
		t.Fatal(err)
	}
	refused := func(call *slash.Call) {
		t.Helper()
		call.Argument = "add telegram 999"
		if said, err := c.run(ctx, call); err == nil || !strings.Contains(err.Error(), "Only an approver") {
			t.Fatalf("taken: %q, %v", said, err)
		}
	}
	// Someone let in is no approver, an approver is one only in a chat of their own, and a session nobody types into never is
	refused(session("telegram", &sessionsv1.Peer{UserId: "222", ChatId: "222", ChatType: access.Direct}))
	refused(session("telegram", &sessionsv1.Peer{UserId: "111", ChatId: "-100200", ChatType: access.Group}))
	refused(session("discord", &sessionsv1.Peer{UserId: "111", ChatId: "111", ChatType: access.Direct}))
	refused(session("cron", nil))
	if approved, _, _ := c.access.People(cfg); len(approved) != 0 {
		t.Fatalf("someone was added all the same: %+v", approved)
	}
	own := session("telegram", &sessionsv1.Peer{UserId: "111", ChatId: "111", ChatType: access.Direct})
	if said := run(t, c, own, "add telegram 999"); said != "999 may write on Telegram now." {
		t.Fatalf("add said %q", said)
	}
}
