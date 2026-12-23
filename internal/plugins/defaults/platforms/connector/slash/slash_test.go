package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	connectorconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/config"
	connectorgateway "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/gateway"
	connectorserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/server"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestLinkFromAChatIsHeldToTheSendersStanding verifies that /connector link and /connector unlink, which change which chat accounts
// reach the agent past its allowlist and pairing, are held from a chat app as /pairing holds a sender: an approver in a direct chat with
// the bot gets as far as making a code or unlinking, while a sender who is no approver, an approver in a group, an approver of another
// app, a run a chat sender's job started in a local session and a shared chat are refused before anything is asked of the connector.
// icebath's own surfaces go on, and reading the link's state stays open to every sender.
func TestLinkFromAChatIsHeldToTheSendersStanding(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: gatewayconfig.Key, Title: "Chat apps"}})
	accessconfig.Register(cfg)
	connectorconfig.Register(cfg)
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
	if err := cfg.Set(accessconfig.Admins, []string{"telegram:111"}); err != nil {
		t.Fatal(err)
	}
	store, err := host.Of(cfg)
	if err != nil {
		t.Fatal(err)
	}
	session := func(source string, peer *sessionsv1.Peer) *slash.Call {
		t.Helper()
		made, err := store.Create(context.Background(), &sessionsv1.Session{Profile: "default", Source: source, Directory: dir, Peer: peer})
		if err != nil {
			t.Fatal(err)
		}
		return &slash.Call{SessionID: made.GetId(), Platform: source, Config: cfg}
	}
	// The profile fronts no chat app and has no connector, so a link that gets as far as choosing the chat app to make a code for stops
	// there, and an unlink that gets as far as the connector is told none is set up.
	const madeCode, unlinked = "fronts no chat apps", "No connector is set up"
	verbs := connectorserver.Register(&server.Registry{}, cfg, connectorgateway.Register(&gateway.Registry{}))
	c := commands{verbs: verbs, sessions: &host.Registry}
	run := func(ctx context.Context, call *slash.Call, argument string) error {
		call.Argument = argument
		_, err := c.run(ctx, call)
		return err
	}
	approver := &sessionsv1.Peer{UserId: "111", ChatId: "111", ChatType: access.Direct}
	for name, call := range map[string]*slash.Call{
		"an approver in a direct chat": session("telegram", approver),
		"the terminal":                 session("tui", nil),
	} {
		if err := run(context.Background(), call, "link"); err == nil || !strings.Contains(err.Error(), madeCode) {
			t.Errorf("/connector link from %s = %v, want it to go on to make a code", name, err)
		}
		if err := run(context.Background(), call, "unlink telegram 222"); err == nil || !strings.Contains(err.Error(), unlinked) {
			t.Errorf("/connector unlink from %s = %v, want it to go on to the connector", name, err)
		}
	}
	const refusal = "only approvers in a direct chat"
	for name, call := range map[string]*slash.Call{
		"a sender who is no approver":     session("telegram", &sessionsv1.Peer{UserId: "222", ChatId: "222", ChatType: access.Direct}),
		"an approver in a group":          session("telegram", &sessionsv1.Peer{UserId: "111", ChatId: "-100200", ChatType: access.Group}),
		"an approver of another chat app": session("discord", &sessionsv1.Peer{UserId: "111", ChatId: "111", ChatType: access.Direct}),
		"a chat whose session is gone":    {SessionID: "missing", Platform: "telegram", Config: cfg},
	} {
		for _, argument := range []string{"link", "LINK telegram", "unlink telegram 333"} {
			if err := run(context.Background(), call, argument); err == nil || !strings.Contains(err.Error(), refusal) {
				t.Errorf("/connector %s from %s = %v, want it refused", argument, name, err)
			}
		}
		// Reading the link's state changes nothing, so it stays open.
		if err := run(context.Background(), call, "status"); err != nil && strings.Contains(err.Error(), refusal) {
			t.Errorf("/connector status from %s = %v, want it answered", name, err)
		}
	}
	// A job a chat sender started runs in a local session with the sender as its author, and is no approver in a direct chat.
	job := tools.WithAuthor(context.Background(), tools.Author{ID: "111", Name: "Ann"})
	if err := run(job, session("tui", nil), "link"); err == nil || !strings.Contains(err.Error(), refusal) {
		t.Errorf("/connector link from a chat sender's job = %v, want it refused", err)
	}
	const shared = "This session is shared with everyone in this chat, so protections cannot be turned off here."
	err = run(tools.WithGuard(context.Background(), shared), session("telegram", approver), "link")
	if err == nil || !strings.Contains(err.Error(), shared) || strings.Contains(err.Error(), madeCode) {
		t.Errorf("/connector link from a shared chat = %v, want it refused before a code is made", err)
	}
}
