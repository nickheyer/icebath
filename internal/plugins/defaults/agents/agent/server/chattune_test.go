package server_test

import (
	"context"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/botdesktop"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/delegation"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/models"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentserver "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Wire that answers every request of a session at once and keeps what the session was sent
type taped struct {
	mu    sync.Mutex
	asked []asked
}

// One request of a session: the model it went to and the system prompt it carried
type asked struct {
	model, system string
}

func (w *taped) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
		return tape{wire: w, route: route}, nil
	}}
}

type tape struct {
	wire  *taped
	route provider.Route
}

func (c tape) Route() provider.Route { return c.route }

func (c tape) Stream(_ context.Context, request *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	if request.SessionID == "" {
		return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: `{"title": "Greeting"}`}, FinishReason: "stop"}, nil
	}
	made := asked{model: c.route.Model}
	for _, message := range request.Messages {
		if message.GetRole() == sessionsv1.Role_ROLE_SYSTEM {
			made.system += message.GetText()
		}
	}
	c.wire.mu.Lock()
	c.wire.asked = append(c.wire.asked, made)
	c.wire.mu.Unlock()
	return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "ok"}, FinishReason: "stop"}, nil
}

// An agent over a session store of the test's own, with the provider acme connected for the profile default, and a session of a chat app
func chatting(t *testing.T) (*agentserver.Agent, *config.Config, sessions.Store, *transport.Transport, string) {
	t.Helper()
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
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	settings := cfg.In("default")
	if _, err := providers.Add(settings, "acme", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := providers.Connect(settings, "acme", "", "", "", map[string]any{providerconfig.APIKeyField: "key-default"}); err != nil {
		t.Fatal(err)
	}
	// The provider's default model, which a session that names no model takes
	if err := settings.Set(providerconfig.Key+".acme."+providerconfig.DefaultModel, "a1"); err != nil {
		t.Fatal(err)
	}
	// A known window, otherwise each reply asks acme.test over the network for it
	if err := settings.Set(modelsconfig.Overrides, map[string]any{"acme": map[string]any{modelsconfig.EveryModel: map[string]any{
		modelsconfig.OverrideContext: 128000}}}); err != nil {
		t.Fatal(err)
	}
	store, err := host.Current()
	if err != nil {
		t.Fatal(err)
	}
	session, err := store.Create(context.Background(), &sessionsv1.Session{Directory: dir, Profile: "default", Source: "testapp"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		agent.Close()
		host.Close()
	})
	return agent, cfg, store, wires, session.GetId()
}

func TestChatsTuneTheirSessions(t *testing.T) {
	agent, cfg, store, wires, id := chatting(t)
	if err := cfg.In("default").Set(agentconfig.SystemPrompt, "Sign every reply."); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	w := &taped{}
	wires.Register(w)
	chats := agent.Chats()
	events, err := chats.Follow(ctx, id, true)
	if err != nil {
		t.Fatal(err)
	}
	var heard []string
	var hearing sync.Mutex
	go func() {
		for event := range events {
			hearing.Lock()
			if event.Notice != "" {
				heard = append(heard, event.Notice)
			}
			hearing.Unlock()
		}
	}()
	// What the session is sent for its next message, once its reply is kept
	reply := func() asked {
		t.Helper()
		w.mu.Lock()
		before := len(w.asked)
		w.mu.Unlock()
		if err := agent.Send(ctx, id, "hi"); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			w.mu.Lock()
			count := len(w.asked)
			var last asked
			if count > before {
				last = w.asked[count-1]
			}
			w.mu.Unlock()
			messages, _ := store.Messages(ctx, id, sessions.Model)
			if count > before && len(messages) > 0 && messages[len(messages)-1].GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
				return last
			}
			if time.Now().After(deadline) {
				var texts []string
				for _, message := range messages {
					texts = append(texts, message.GetRole().String()+": "+message.GetText())
				}
				hearing.Lock()
				defer hearing.Unlock()
				t.Fatalf("the session was sent nothing more, %d requests, holds %q and said %q", count, texts, heard)
			}
		}
	}
	own := func() map[string]any {
		t.Helper()
		kept, err := store.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if overrides := sessions.OverridesOf(kept); overrides != nil {
			return overrides.Values
		}
		return map[string]any{}
	}
	// The instructions of the chat are told after those of every session, and the model of its rules answers
	if err := chats.Tune(ctx, id, gateway.Tuning{Instructions: " Answer in French. ", Skills: []string{"notes, trips", "notes"}, Model: "a2"}); err != nil {
		t.Fatal(err)
	}
	if got := reply(); !strings.Contains(got.system, "Sign every reply.\n\nAnswer in French.") || got.model != "a2" {
		t.Fatalf("the session was sent model %q and %q", got.model, got.system)
	}
	if kept := own(); kept[agentconfig.ChatInstructions] != "Answer in French." || kept[agentconfig.ChatModel] != "\na2" {
		t.Fatalf("the session keeps %+v", kept)
	}
	if kept, _ := store.Get(ctx, id); !strings.Contains(kept.GetModelConfig(), `"_skills":["notes","trips"]`) {
		t.Fatalf("the session keeps %s", kept.GetModelConfig())
	}
	// A model the user picks in the chat holds while the rules name the same one
	if _, err := agent.SetModel(ctx, id, "", "a3", false); err != nil {
		t.Fatal(err)
	}
	if err := chats.Tune(ctx, id, gateway.Tuning{Instructions: "Answer in French.", Skills: []string{"notes", "trips"}, Model: "a2"}); err != nil {
		t.Fatal(err)
	}
	if got := reply(); got.model != "a3" {
		t.Fatalf("the model the user picked gave way to %q", got.model)
	}
	// Rules that name nothing more take what they said away, and the session answers as any other again
	if err := chats.Tune(ctx, id, gateway.Tuning{}); err != nil {
		t.Fatal(err)
	}
	if got := reply(); strings.Contains(got.system, "French") || !strings.Contains(got.system, "Sign every reply.") || got.model != "a1" {
		t.Fatalf("the session was sent model %q and %q", got.model, got.system)
	}
	if kept := own(); len(kept) != 0 {
		t.Fatalf("the session keeps %+v", kept)
	}
	if kept, _ := store.Get(ctx, id); strings.Contains(kept.GetModelConfig(), "_skills") {
		t.Fatalf("the session keeps %s", kept.GetModelConfig())
	}
	// A provider the profile has not is said, and the rest of the rules still hold
	if err := chats.Tune(ctx, id, gateway.Tuning{Instructions: "Be brief.", Provider: "nowhere", Model: "n1"}); err == nil {
		t.Fatal("a provider the profile has not was taken")
	}
	if got := reply(); !strings.Contains(got.system, "Be brief.") || got.model != "a1" {
		t.Fatalf("the session was sent model %q and %q", got.model, got.system)
	}
	if err := chats.Tune(ctx, "no such session", gateway.Tuning{}); err == nil {
		t.Fatal("a session that is not there was tuned")
	}
}

// Wire whose requests of a session wait until the test lets them go, and that counts those dropped while they waited
type held struct {
	mu      sync.Mutex
	asked   int
	dropped int
	release chan struct{}
	// What the user wrote last in each request, as the model was sent it
	texts []string
}

func (w *held) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
		return holding{wire: w, route: route}, nil
	}}
}

type holding struct {
	wire  *held
	route provider.Route
}

func (c holding) Route() provider.Route { return c.route }

func (c holding) Stream(ctx context.Context, request *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	if request.SessionID == "" {
		return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: `{"title": "Greeting"}`}, FinishReason: "stop"}, nil
	}
	last := ""
	for _, message := range request.Messages {
		if message.GetRole() == sessionsv1.Role_ROLE_USER {
			last = message.GetText()
		}
	}
	c.wire.mu.Lock()
	c.wire.asked++
	c.wire.texts = append(c.wire.texts, last)
	c.wire.mu.Unlock()
	select {
	case <-c.wire.release:
		return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "ok"}, FinishReason: "stop"}, nil
	case <-ctx.Done():
		c.wire.mu.Lock()
		c.wire.dropped++
		c.wire.mu.Unlock()
		return nil, ctx.Err()
	}
}

func TestMessagesSentInARowDoNotStopTheReply(t *testing.T) {
	agent, cfg, _, wires, id := chatting(t)
	if err := cfg.In("default").Set(agentconfig.BusyInputMode, agentconfig.BusyInterrupt); err != nil {
		t.Fatal(err)
	}
	w := &held{release: make(chan struct{})}
	wires.Register(w)
	var once sync.Once
	release := func() { once.Do(func() { close(w.release) }) }
	defer release()
	chats := agent.Chats()
	ctx := context.Background()
	events, err := chats.Follow(ctx, id, true)
	if err != nil {
		t.Fatal(err)
	}
	counts := func() (int, int) {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.asked, w.dropped
	}
	until := func(what string, ok func(asked, dropped int) bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			asked, dropped := counts()
			if ok(asked, dropped) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %d asked, %d dropped", what, asked, dropped)
			}
		}
	}
	// What the chat hears until the event waited for, failing on one it must not hear before it
	heard := func(what string, wanted, banned func(gateway.Event) bool) {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for {
			select {
			case event, ok := <-events:
				if !ok {
					t.Fatal("the chat stopped hearing of its session")
				}
				if banned != nil && banned(event) {
					t.Fatalf("%s: the chat heard %+v first", what, event)
				}
				if wanted(event) {
					return
				}
			case <-deadline:
				t.Fatalf("%s: the chat never heard it", what)
			}
		}
	}
	// What the model read last of the user in each request, waited for until one matches
	reads := func(what string, ok func(text string) bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			w.mu.Lock()
			found, texts := slices.ContainsFunc(w.texts, ok), slices.Clone(w.texts)
			w.mu.Unlock()
			if found {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %q", what, texts)
			}
		}
	}
	cut := func(event gateway.Event) bool { return event.Cut }
	const corrected, spoken = "[This response was interrupted by a user correction.]", "interrupted your previous spoken reply"
	if err := chats.Send(ctx, id, gateway.Said{Text: "first", Grace: time.Hour}); err != nil {
		t.Fatal(err)
	}
	until("the reply never began", func(asked, _ int) bool { return asked == 1 })
	// A message that comes just after the reply began waits for the reply
	if err := chats.Send(ctx, id, gateway.Said{Text: "second", Grace: time.Hour}); err != nil {
		t.Fatal(err)
	}
	heard("the message sent in a row was not queued", func(event gateway.Event) bool { return event.Taken == gateway.TakenQueued }, cut)
	if asked, dropped := counts(); asked != 1 || dropped != 0 {
		t.Fatalf("a message sent in a row stopped the reply: %d asked, %d dropped", asked, dropped)
	}
	// One that comes later, or with no wait asked for, corrects the reply: the request in flight is dropped alone, the reply goes on
	if err := chats.Send(ctx, id, gateway.Said{Text: "third"}); err != nil {
		t.Fatal(err)
	}
	until("the request in flight was not dropped", func(_, dropped int) bool { return dropped == 1 })
	// The chat hears of the correction and never of a stop, and what it still reads aloud of the dropped response stops on it
	heard("the chat never heard of the correction", func(event gateway.Event) bool { return event.Taken == gateway.TakenRedirected }, cut)
	until("the model was not asked again", func(asked, _ int) bool { return asked == 2 })
	reads("the model never read the correction", func(text string) bool {
		return strings.Contains(text, corrected) && strings.Contains(text, "third") && !strings.Contains(text, spoken)
	})
	// What a user said over a reply read aloud corrects it as well, and tells the model that its spoken reply was cut off
	if err := chats.Send(ctx, id, gateway.Said{Text: "fourth", Spoken: true, Cut: true}); err != nil {
		t.Fatal(err)
	}
	until("the request in flight was not dropped for the spoken correction", func(_, dropped int) bool { return dropped == 2 })
	heard("the chat never heard of the spoken correction", func(event gateway.Event) bool { return event.Taken == gateway.TakenRedirected }, cut)
	until("the model was not asked again after the spoken correction", func(asked, _ int) bool { return asked == 3 })
	reads("the model was never told its spoken reply was cut off", func(text string) bool {
		note := strings.Index(text, spoken)
		return note >= 0 && strings.Contains(text, corrected) && strings.LastIndex(text, "fourth") > note
	})
	// A message with an image is no correction the reply can take, so it stops the reply as the settings say
	picture := image.NewRGBA(image.Rect(0, 0, 1, 1))
	file, err := os.Create(filepath.Join(t.TempDir(), "dot.png"))
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(file, picture); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := chats.Send(ctx, id, gateway.Said{Text: "fifth", Files: []gateway.File{{Kind: gateway.Image, MIME: "image/png",
		Path: file.Name()}}}); err != nil {
		t.Fatal(err)
	}
	until("the reply was not stopped", func(_, dropped int) bool { return dropped == 3 })
	// The chat hears that the reply was stopped, so what it still reads aloud of it stops too
	heard("the chat never heard that the reply was stopped", func(event gateway.Event) bool { return event.Cut && event.Notice != "" }, nil)
	// The message that waited for the reply is sent once the reply stopped
	release()
	reads("the message that waited was never sent", func(text string) bool { return strings.HasSuffix(text, "second") })
}
