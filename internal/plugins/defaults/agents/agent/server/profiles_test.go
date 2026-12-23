package server_test

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/botdesktop"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/delegation"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/models"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/server"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/projects"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/trajectories"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

type specs struct{}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{Name: "acme", BaseURL: "https://acme.test/v1", Mode: provider.ModeChatCompletions, Auth: provider.AuthAPIKey}}
}

// wire blocks until expect sessions send requests concurrently, failing if they serialize.
type wire struct {
	expect int
	mu     sync.Mutex
	seen   map[string]provider.Route
	all    chan struct{}
	done   chan string
}

func (w *wire) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
		return client{wire: w, route: route}, nil
	}}
}

type client struct {
	wire  *wire
	route provider.Route
}

func (c client) Route() provider.Route { return c.route }

func (c client) Stream(ctx context.Context, request *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	// Answer sessionless helper calls (e.g., title generation) immediately.
	if request.SessionID == "" {
		return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: `{"title": "Greeting"}`}, FinishReason: "stop"}, nil
	}
	w := c.wire
	w.mu.Lock()
	w.seen[request.SessionID] = c.route
	if len(w.seen) == w.expect {
		close(w.all)
	}
	w.mu.Unlock()
	select {
	case <-w.all:
	case <-time.After(5 * time.Second):
		return nil, context.DeadlineExceeded
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { w.done <- request.SessionID }()
	return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "ok"}, FinishReason: "stop"}, nil
}

func TestSessionsOnProfilesAtOnce(t *testing.T) {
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
	providers := provider.New(cfg)
	providers.Register(specs{})
	creds := credentials.New()
	creds.Register(credentials.Keyed{Provider: "acme"})
	wires := transport.New(cfg)
	toolset := tools.New(cfg, nil)
	agentconfig.Register(cfg, providers.Options, func(*config.Config) func() []config.Option { return func() []config.Option { return nil } }, providers.Kept, nil)
	catalog := models.New(cfg, &providers.Registry)
	helpers := auxiliary.New(cfg, &providers.Registry, catalog, nil)
	checks := new(approvals.Registry)
	approvals.New(cfg, helpers, nil).Register(checks)
	agent := agentserver.Register(&server.New(cfg).Registry, cfg, &providers.Registry, &wires.Registry, &creds.Registry, &catalog.Registry, &toolset.Registry,
		&host.Registry, &slash.New().Registry, &helpers.Registry, &prompt.New().Registry, checks, new(web.Registry), new(skills.Registry),
		&contexts.New(cfg, &toolset.Registry).Registry, new(terminal.Registry), new(worktrees.Registry), new(delegation.Registry),
		new(botdesktop.Registry), new(hooks.Registry), new(projects.Registry), new(trajectories.Registry))
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}

	// Create three sessions across two profiles with distinct keys and models.
	keys := map[string]string{"default": "key-default", "work": "key-work"}
	for profile, key := range keys {
		if err := os.MkdirAll(cfg.ProfileDir(profile), 0o700); err != nil {
			t.Fatal(err)
		}
		settings := cfg.In(profile)
		if _, err := providers.Add(settings, "acme", "", "", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := providers.Connect(settings, "acme", "", "", "", map[string]any{providerconfig.APIKeyField: key}); err != nil {
			t.Fatal(err)
		}
		// Set default model for sessions without an explicit model.
		if err := settings.Set(providerconfig.Key+".acme."+providerconfig.DefaultModel, "a1"); err != nil {
			t.Fatal(err)
		}
		// Configure a known context window to avoid network probing.
		if err := settings.Set(modelsconfig.Overrides, map[string]any{"acme": map[string]any{modelsconfig.EveryModel: map[string]any{
			modelsconfig.OverrideContext: 128000}}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.In("work").Set(agentconfig.Model, "w1"); err != nil {
		t.Fatal(err)
	}
	store, err := host.Current()
	if err != nil {
		t.Fatal(err)
	}
	profileOf := map[string]string{}
	for _, profile := range []string{"default", "work", "work"} {
		session, err := store.Create(context.Background(), &sessionsv1.Session{Directory: dir, Profile: profile})
		if err != nil {
			t.Fatal(err)
		}
		profileOf[session.GetId()] = profile
	}

	w := &wire{expect: len(profileOf), seen: map[string]provider.Route{}, all: make(chan struct{}), done: make(chan string, len(profileOf))}
	wires.Register(w)
	for id := range profileOf {
		if err := agent.Send(context.Background(), id, "hi"); err != nil {
			t.Fatal(err)
		}
	}
	for range profileOf {
		select {
		case <-w.done:
		case <-time.After(10 * time.Second):
			t.Fatalf("only %d of %d sessions ran concurrently", len(w.seen), len(profileOf))
		}
	}
	for id, profile := range profileOf {
		route := w.seen[id]
		want := map[string]string{"default": "a1", "work": "w1"}[profile]
		if route.APIKey != keys[profile] || route.Model != want {
			t.Errorf("session on %s used key %q and model %q", profile, route.APIKey, route.Model)
		}
	}

	// Moving a session to another profile updates only that session.
	var moved string
	for id, profile := range profileOf {
		if profile == "default" {
			moved = id
		}
	}
	// Wait for the previous turn to finish storing before switching profiles.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		_, err := agent.Profile(context.Background(), moved, "work")
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	if session, _ := store.Get(context.Background(), moved); session.GetProfile() != "work" || cfg.Profile() != "default" {
		t.Fatalf("moved session is on %q, profile in use %q", session.GetProfile(), cfg.Profile())
	}
	if _, err := agent.Profile(context.Background(), moved, "nowhere"); err == nil {
		t.Fatal("expected error when moving to a nonexistent profile")
	}
	if err := agent.Close(); err != nil {
		t.Fatal(err)
	}
	if err := host.Close(); err != nil {
		t.Fatal(err)
	}
}
