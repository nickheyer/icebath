package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	botsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	profiles "github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	botsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/bots/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/bots/v1/botsv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// watched builds the bots verbs over a settings folder with a bot on the default profile, and a BotsService client served in this
// process.
func watched(t *testing.T) (*Verbs, botsv1connect.BotsServiceClient) {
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
	store := mail.New(cfg, host)
	t.Cleanup(func() {
		store.Close()
		host.Close()
		shells.Close()
		stores.Close()
		cfg.Close()
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{profiles.Default, "helper"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use(profiles.Default); err != nil {
		t.Fatal(err)
	}
	bot := true
	if err := profiles.WriteMeta(cfg.ProfileDir(profiles.Default), profiles.MetaUpdate{Bot: &bot}); err != nil {
		t.Fatal(err)
	}
	bots := roster.New(cfg, nil, store)
	v := &Verbs{config: cfg, store: store, bots: bots, relay: relay.New(cfg, store, bots, host, nil, &stores.Registry, nil), host: host}
	services := connect.NewServer()
	botsv1connect.RegisterBotsServiceHandler(services, &service{config: cfg, store: store, verbs: v})
	return v, botsv1connect.NewBotsServiceClient(connect.NewClient(connectinprocess.New(services)))
}

// handles returns the bot handles in a roster, in order.
func handles(listed *botsv1.RosterResponse) []string {
	out := make([]string, len(listed.GetBots()))
	for i, bot := range listed.GetBots() {
		out[i] = bot.GetHandle()
	}
	return out
}

// TestWatchSendsTheRosterAndTheBotThenEachChange verifies that Watch sends the roster and the followed bot with snapshot_end first,
// then the roster when a bot is added, and the bot with a new message and its reason in words when a message to it is refused.
func TestWatchSendsTheRosterAndTheBotThenEachChange(t *testing.T) {
	v, client := watched(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	stream, err := client.Watch(ctx, &botsv1.WatchRequest{Profile: profiles.Default, Bot: mail.DefaultHandle, Messages: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil {
		t.Fatalf("reading the snapshot: %v", err)
	}
	if !first.GetSnapshotEnd() || !slices.Equal(handles(first.GetRoster()), []string{mail.DefaultHandle}) ||
		first.GetBot().GetBot().GetHandle() != mail.DefaultHandle || !slices.Contains(first.GetRoster().GetOthers(), "helper") {
		t.Fatalf("snapshot: want the default bot, helper among the other profiles, and the followed bot, got %v", first)
	}
	title := "Helper"
	if _, _, err := v.Add(ctx, From{Profile: profiles.Default}, "helper", &title); err != nil {
		t.Fatalf("adding helper as a bot: %v", err)
	}
	for {
		next, err := stream.Receive()
		if err != nil {
			t.Fatalf("waiting for the roster with helper: %v", err)
		}
		if next.GetSnapshotEnd() {
			t.Fatal("a message after the snapshot set snapshot_end")
		}
		if slices.Contains(handles(next.GetRoster()), "helper") {
			break
		}
	}
	target, ok := v.bots.Here(profiles.Default)
	if !ok {
		t.Fatal("the default profile is not a bot")
	}
	refused := relay.Compose(mail.Author{Kind: mail.FromPerson, Profile: "helper", Handle: "helper", Name: "Helper"}, target, "Hello.")
	if _, err := v.store.Withhold(ctx, refused, mail.Suppressed, "Failure reports are off for this bot."); err != nil {
		t.Fatalf("recording a withheld message: %v", err)
	}
	want := reasoned(lang.English(), mail.Suppressed)
	for {
		next, err := stream.Receive()
		if err != nil {
			t.Fatalf("waiting for the withheld message: %v", err)
		}
		messages := next.GetBot().GetMessages()
		if at := slices.IndexFunc(messages, func(message *botsv1.Message) bool { return message.GetId() == refused.ID }); at >= 0 {
			if got := messages[at].GetReasonWords(); got != want {
				t.Fatalf("withheld message words: want %q, got %q", want, got)
			}
			return
		}
	}
}

// TestEveryBotReasonHasWords verifies that every reason code a bot message records has its own sentences, and that an unknown code and
// a reason in words come back as sentences.
func TestEveryBotReasonHasWords(t *testing.T) {
	said := lang.English()
	for _, code := range []string{mail.Busy, mail.Expired, mail.Looping, mail.NotSent, mail.NoBot, mail.CutOff, mail.Deadline,
		mail.Stopped, mail.Unreached, mail.Rejected, mail.Suppressed, mail.Offline, mail.Lapsed, mail.Unsure, mail.Unknown, "cancelled",
		"runtime_unavailable", "unknown_profile", "invalid_params", "auth", "rate_limit", "quota", "context_overflow", "invalid_request",
		"model_not_found", "server", "network", "content_filter", "empty_response"} {
		if words := gloss(said, code); words == "" || strings.Contains(words, "_") || !strings.HasSuffix(words, ".") {
			t.Errorf("reason %s: want its own sentences, got %q", code, words)
		}
	}
	for given, want := range map[string]string{"": "", "disk_full": "Disk full.", "The peer said no": "The peer said no."} {
		if got := reasoned(said, given); got != want {
			t.Errorf("reasoned(%q) = %q, want %q", given, got, want)
		}
	}
}

// TestLocalVerbsReferBotsElsewhereToTheirHome verifies that a verb for local bots refuses a handle for a bot on a peer or a connection
// with words that say where to manage it, and keeps the no_bot code for a name that matches nothing.
func TestLocalVerbsReferBotsElsewhereToTheirHome(t *testing.T) {
	v, _ := watched(t)
	for _, words := range []string{"@lab/" + mail.DefaultHandle, mail.DefaultHandle + "@lab", "lab/helper"} {
		_, err := v.local(t.Context(), words)
		if Code(err) != relay.CodeRefused || !strings.Contains(err.Error(), "managed there") {
			t.Errorf("local(%q): want a refusal that names where the bot is managed, got %v", words, err)
		}
	}
	if _, err := v.local(t.Context(), "nobody"); Code(err) != relay.CodeNoBot {
		t.Errorf("local(nobody): want code %s, got %v", relay.CodeNoBot, err)
	}
	if found, err := v.local(t.Context(), "@"+mail.DefaultHandle); err != nil || found.Profile != profiles.Default {
		t.Errorf("local(@%s): want the bot on the default profile, got %+v, %v", mail.DefaultHandle, found, err)
	}
}

// TestARemovedBotReadsTheSameLiveAndLater verifies that a Watch that follows a bot ends when /bots remove takes the bot off the roster
// with the same not_found code and words that a Watch opened afterwards gets, that the words say how to add the bot back, and that a
// bot added back can be followed again.
func TestARemovedBotReadsTheSameLiveAndLater(t *testing.T) {
	v, client := watched(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	from, title := From{Profile: profiles.Default}, "Helper"
	if _, _, err := v.Add(ctx, from, "helper", &title); err != nil {
		t.Fatalf("adding helper as a bot: %v", err)
	}
	request := &botsv1.WatchRequest{Profile: profiles.Default, Bot: "helper"}
	live, err := client.Watch(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	if first, err := live.Receive(); err != nil || !first.GetSnapshotEnd() || first.GetBot().GetBot().GetHandle() != "helper" {
		t.Fatalf("snapshot: want helper followed, got %v, %v", first, err)
	}
	if _, err := v.Remove(ctx, from, "helper"); err != nil {
		t.Fatalf("removing helper: %v", err)
	}
	var ended error
	for ended == nil {
		_, ended = live.Receive()
	}
	later, err := client.Watch(ctx, request)
	if err == nil {
		defer later.Close()
		_, err = later.Receive()
	}
	if connect.CodeOf(ended) != connect.CodeNotFound || connect.CodeOf(err) != connect.CodeNotFound || ended.Error() != err.Error() ||
		!strings.Contains(err.Error(), "/bots add helper") {
		t.Fatalf("removed bot: want not_found with the same words live (%v) and later (%v), naming /bots add helper", ended, err)
	}
	if _, _, err := v.Add(ctx, from, "helper", &title); err != nil {
		t.Fatalf("adding helper back: %v", err)
	}
	again, err := client.Watch(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if first, err := again.Receive(); err != nil || first.GetBot().GetBot().GetHandle() != "helper" {
		t.Fatalf("watching helper added back: want it followed, got %v, %v", first, err)
	}
	if _, ok, err := v.store.Unlisted(ctx, "helper"); err != nil || ok {
		t.Fatalf("bot added back: want its removal record gone, got %t, %v", ok, err)
	}
}
