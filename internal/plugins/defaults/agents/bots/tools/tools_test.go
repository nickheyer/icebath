package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	botsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	profiles "github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// messenger sets up the default profile as a bot in a test folder, with the relay over its session store the way icebath sets them up, and
// returns the message tool over them, the settings and the store
func messenger(t *testing.T) (registrant, *config.Config, sessions.Store) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	stores := sessions.New(cfg, nil)
	botsconfig.Register(cfg)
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
	if err := os.MkdirAll(cfg.ProfileDir(profiles.Default), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use(profiles.Default); err != nil {
		t.Fatal(err)
	}
	bot := true
	if err := profiles.WriteMeta(cfg.ProfileDir(profiles.Default), profiles.MetaUpdate{Bot: &bot}); err != nil {
		t.Fatal(err)
	}
	store, err := host.Store(cfg.In(profiles.Default))
	if err != nil {
		t.Fatal(err)
	}
	return registrant{relay: relay.New(cfg, nil, nil, host, nil, &stores.Registry, nil), bots: roster.New(cfg, nil, nil)}, cfg, store
}

// Only the session that holds the Bot Session title speaks for the bot: a clone that carries the Bot Session mark is refused before
// anything is checked or sent, and the Bot Session itself passes on to the checks of the message
func TestMessagesLeaveTheBotSessionAlone(t *testing.T) {
	ctx := t.Context()
	r, cfg, store := messenger(t)
	chat, err := r.relay.Chat(ctx, profiles.Default, true)
	if err != nil {
		t.Fatal(err)
	}
	clone, err := store.Create(ctx, &sessionsv1.Session{Profile: profiles.Default, Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Configure(ctx, clone.GetId(), map[string]any{botsconfig.Chat: true}, nil, false); err != nil {
		t.Fatal(err)
	}
	if clone, err = store.Get(ctx, clone.GetId()); err != nil {
		t.Fatal(err)
	}
	reason := func(session *sessionsv1.Session) string {
		t.Helper()
		settings := cfg.In(profiles.Default).With(sessions.OverridesOf(session).Layer())
		answer, err := r.send(ctx, &tools.Call{SessionID: session.GetId(), Env: &tools.Env{Config: settings}}, input{Target: "researcher"})
		if err != nil {
			t.Fatal(err)
		}
		var said map[string]any
		if err := json.Unmarshal([]byte(answer), &said); err != nil {
			t.Fatalf("the tool answered %q: %v", answer, err)
		}
		text, _ := said["reason"].(string)
		return text
	}
	if got := reason(clone); got != "not_bot_chat" {
		t.Errorf("a marked clone of the Bot Session is answered with the reason %q, want not_bot_chat", got)
	}
	if got := reason(chat); got != "invalid" {
		t.Errorf("the Bot Session is answered with the reason %q, want invalid for the missing message", got)
	}
}

// A read of a transcript that asks for previews keeps the answers of the message tool whole, as upstream keeps them among its card tools:
// an answer is the record of a message handed to another bot
func TestMessageAnswersStayWhole(t *testing.T) {
	defs := registrant{}.Tools()
	if len(defs) != 1 || defs[0].Name != roster.Tool {
		t.Fatalf("the bot tools are %d, want %s alone", len(defs), roster.Tool)
	}
	if got := defs[0].Preview; !got.Whole || got.Long || len(got.Bodies) > 0 || len(got.Scalars) > 0 {
		t.Errorf("%s declares the preview %+v, want it whole and nothing more", roster.Tool, got)
	}
}
