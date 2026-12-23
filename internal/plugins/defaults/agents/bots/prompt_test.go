package bots

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	botsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	profiles "github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// teammates initializes a test profile as a bot with its relay, roster, and session store.
func teammates(t *testing.T) (sections, *config.Config, sessions.Store) {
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
	messages := relay.New(cfg, nil, nil, host, nil, &stores.Registry, nil)
	return sections{bots: roster.New(cfg, nil, nil), relay: messages}, cfg, store
}

// Verify that teammate rules are injected only into the active Bot Session, not clones or unmarked sessions.
func TestTeammateRulesBelongToTheBotSessionAlone(t *testing.T) {
	ctx := t.Context()
	s, cfg, store := teammates(t)
	chat, err := s.relay.Chat(ctx, profiles.Default, true)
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
	settings := func(session *sessionsv1.Session) *config.Config {
		return cfg.In(profiles.Default).With(sessions.OverridesOf(session).Layer())
	}
	if !settings(clone).GetBool(botsconfig.Chat) || !settings(chat).GetBool(botsconfig.Chat) {
		t.Fatal("both the Bot Session and its clone should have the Chat flag set")
	}
	found, err := s.Sections(ctx, &prompt.Env{Config: settings(chat), SessionID: chat.GetId()})
	if err != nil || len(found) != 1 || found[0].Name != "teammates" || found[0].Text == "" {
		t.Fatalf("Bot Session got sections %v, %v; want teammate rules", found, err)
	}
	for name, env := range map[string]*prompt.Env{
		"marked clone":                     {Config: settings(clone), SessionID: clone.GetId()},
		"unmarked session":                 {Config: cfg.In(profiles.Default), SessionID: clone.GetId()},
		"active session config with clone": {Config: settings(chat), SessionID: clone.GetId()},
	} {
		if found, err := s.Sections(ctx, env); err != nil || len(found) != 0 {
			t.Errorf("%s got sections %v, %v; want no sections", name, found, err)
		}
	}
}
