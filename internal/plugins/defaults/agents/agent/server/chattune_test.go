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

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/botdesktop"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/delegation"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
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
	runs "github.com/lotekrelay/icebath/v2/internal/runner"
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

// taped responds immediately and records each request's model and system prompt.
type taped struct {
	mu    sync.Mutex
	asked []asked
}

// asked records a single request's model and concatenated system prompt.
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

// chatting sets up an Agent with a temporary store, the acme provider, and a testapp chat session.
func chatting(t *testing.T) (*agentserver.Agent, *config.Config, sessions.Store, *transport.Transport, string) {
	t.Helper()
	return chattingWith(t, slash.New())
}

// commandQuiet is how long the runs these tests drive follow a command that answered without starting a reply. None of their commands
// sets a reply off a moment later, so a run ends as soon as its session is quiet.
const commandQuiet = 20 * time.Millisecond

// driving returns the Driver of agent for host, ending the run of a command that answered without a reply after commandQuiet.
func driving(agent *agentserver.Agent, host *runs.Runner) agentserver.Driver {
	driver := agent.Drives(host)
	driver.Linger = commandQuiet
	return driver
}

// chattingWith is chatting with the agent's commands looked up in commands, so a test can register the commands it runs.
func chattingWith(t *testing.T, commands *slash.Slash) (*agentserver.Agent, *config.Config, sessions.Store, *transport.Transport, string) {
	t.Helper()
	return chattingOver(t, commands, nil)
}

// chattingOver is chattingWith for a test whose commands need settings and the session stores: prepare, when given, runs with both
// before the default profile is taken into use, so it can register settings sections and commands that read sessions.
func chattingOver(t *testing.T, commands *slash.Slash, prepare func(cfg *config.Config, stores *sessions.Registry)) (*agentserver.Agent,
	*config.Config, sessions.Store, *transport.Transport, string) {
	t.Helper()
	agent, cfg, store, wires, _, id := chattingWithApprovals(t, commands, prepare)
	return agent, cfg, store, wires, id
}

// chattingWithApprovals builds an isolated Agent with access to its Approvals host.
func chattingWithApprovals(t *testing.T, commands *slash.Slash, prepare func(cfg *config.Config, stores *sessions.Registry)) (*agentserver.Agent,
	*config.Config, sessions.Store, *transport.Transport, *approvals.Approvals, string) {
	t.Helper()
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
	appr := approvals.New(cfg, helpers, nil)
	appr.Register(checks)
	agent := agentserver.Register(&server.New(cfg).Registry, cfg, &providers.Registry, &wires.Registry, &creds.Registry, &catalog.Registry, &toolset.Registry,
		&host.Registry, &commands.Registry, &helpers.Registry, &prompt.New().Registry, checks, new(web.Registry), new(skills.Registry),
		&contexts.New(cfg, &toolset.Registry).Registry, new(terminal.Registry), new(worktrees.Registry), new(delegation.Registry),
		new(botdesktop.Registry), new(hooks.Registry), new(projects.Registry), new(trajectories.Registry))
	if prepare != nil {
		prepare(cfg, &host.Registry)
	}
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
	// Set the provider's default model for sessions without an explicit model.
	if err := settings.Set(providerconfig.Key+".acme."+providerconfig.DefaultModel, "a1"); err != nil {
		t.Fatal(err)
	}
	// Pinning a context window avoids network lookups to acme.test.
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
	return agent, cfg, store, wires, appr, session.GetId()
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
	// reply sends "hi" and waits for the recorded request and assistant message.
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
				t.Fatalf("no new request sent: count=%d, messages=%q, notices=%q", count, texts, heard)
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
	// Chat instructions follow global system instructions and the tuned model is used.
	if err := chats.Tune(ctx, id, gateway.Tuning{Instructions: " Answer in French. ", Skills: []string{"notes, trips", "notes"}, Model: "a2"}); err != nil {
		t.Fatal(err)
	}
	if got := reply(); !strings.Contains(got.system, "Sign every reply.\n\nAnswer in French.") || got.model != "a2" {
		t.Fatalf("got model %q and system %q", got.model, got.system)
	}
	if kept := own(); kept[agentconfig.ChatInstructions] != "Answer in French." || kept[agentconfig.ChatModel] != "\na2" {
		t.Fatalf("session overrides = %+v", kept)
	}
	if kept, _ := store.Get(ctx, id); !strings.Contains(kept.GetModelConfig(), `"_skills":["notes","trips"]`) {
		t.Fatalf("session model_config = %s", kept.GetModelConfig())
	}
	// An explicit user model pick persists while the chat's tuned model remains unchanged.
	if _, err := agent.SetModel(ctx, id, "", "a3", false); err != nil {
		t.Fatal(err)
	}
	if err := chats.Tune(ctx, id, gateway.Tuning{Instructions: "Answer in French.", Skills: []string{"notes", "trips"}, Model: "a2"}); err != nil {
		t.Fatal(err)
	}
	if got := reply(); got.model != "a3" {
		t.Fatalf("user model pick overridden by %q", got.model)
	}
	// Clearing tuning restores default system prompt, model, and skills.
	if err := chats.Tune(ctx, id, gateway.Tuning{}); err != nil {
		t.Fatal(err)
	}
	if got := reply(); strings.Contains(got.system, "French") || !strings.Contains(got.system, "Sign every reply.") || got.model != "a1" {
		t.Fatalf("got model %q and system %q", got.model, got.system)
	}
	if kept := own(); len(kept) != 0 {
		t.Fatalf("expected empty overrides, got %+v", kept)
	}
	if kept, _ := store.Get(ctx, id); strings.Contains(kept.GetModelConfig(), "_skills") {
		t.Fatalf("expected _skills cleared, got %s", kept.GetModelConfig())
	}
	// Unknown providers return an error while still applying the remaining tuning fields.
	if err := chats.Tune(ctx, id, gateway.Tuning{Instructions: "Be brief.", Provider: "nowhere", Model: "n1"}); err == nil {
		t.Fatal("expected error for unknown provider")
	}
	if got := reply(); !strings.Contains(got.system, "Be brief.") || got.model != "a1" {
		t.Fatalf("got model %q and system %q", got.model, got.system)
	}
	if err := chats.Tune(ctx, "no such session", gateway.Tuning{}); err == nil {
		t.Fatal("expected error tuning nonexistent session")
	}
}

// held blocks session requests until released and counts canceled requests.
type held struct {
	mu      sync.Mutex
	asked   int
	dropped int
	release chan struct{}
	// Last user message text in each request.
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
	// heard waits for wanted while failing if banned arrives first.
	heard := func(what string, wanted, banned func(gateway.Event) bool) {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for {
			select {
			case event, ok := <-events:
				if !ok {
					t.Fatal("event stream closed unexpectedly")
				}
				if banned != nil && banned(event) {
					t.Fatalf("%s: unexpected event %+v", what, event)
				}
				if wanted(event) {
					return
				}
			case <-deadline:
				t.Fatalf("%s: timed out waiting for event", what)
			}
		}
	}
	// reads waits until a recorded request's last user text satisfies ok.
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
	until("initial reply never started", func(asked, _ int) bool { return asked == 1 })
	// Messages arriving shortly after a reply starts are queued.
	if err := chats.Send(ctx, id, gateway.Said{Text: "second", Grace: time.Hour}); err != nil {
		t.Fatal(err)
	}
	heard("consecutive message was not queued", func(event gateway.Event) bool { return event.Taken == gateway.TakenQueued }, cut)
	if asked, dropped := counts(); asked != 1 || dropped != 0 {
		t.Fatalf("consecutive message interrupted reply: asked=%d, dropped=%d", asked, dropped)
	}
	// Later or ungraced messages redirect the in-flight request without ending the reply.
	if err := chats.Send(ctx, id, gateway.Said{Text: "third"}); err != nil {
		t.Fatal(err)
	}
	until("in-flight request was not canceled", func(_, dropped int) bool { return dropped == 1 })
	// Chat receives a redirect event (not a stop event) so TTS stops without a hard interrupt notice.
	heard("missing redirect event", func(event gateway.Event) bool { return event.Taken == gateway.TakenRedirected }, cut)
	until("model was not re-queried after redirect", func(asked, _ int) bool { return asked == 2 })
	reads("model request missing correction marker", func(text string) bool {
		return strings.Contains(text, corrected) && strings.Contains(text, "third") && !strings.Contains(text, spoken)
	})
	// Spoken corrections with Cut=true redirect and include the spoken interruption note.
	if err := chats.Send(ctx, id, gateway.Said{Text: "fourth", Spoken: true, Cut: true}); err != nil {
		t.Fatal(err)
	}
	until("in-flight request was not canceled for spoken correction", func(_, dropped int) bool { return dropped == 2 })
	heard("missing redirect event for spoken correction", func(event gateway.Event) bool { return event.Taken == gateway.TakenRedirected }, cut)
	until("model was not re-queried after spoken correction", func(asked, _ int) bool { return asked == 3 })
	reads("model request missing spoken interruption note", func(text string) bool {
		note := strings.Index(text, spoken)
		return note >= 0 && strings.Contains(text, corrected) && strings.LastIndex(text, "fourth") > note
	})
	// Messages containing images cannot redirect and fall back to interrupting the reply.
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
	until("reply was not interrupted", func(_, dropped int) bool { return dropped == 3 })
	// Chat receives a Cut notice so TTS playback stops.
	heard("missing stop notice event", func(event gateway.Event) bool { return event.Cut && event.Notice != "" }, nil)
	// Queued messages are sent once the interrupted reply finishes.
	release()
	reads("queued message was never sent", func(text string) bool { return strings.HasSuffix(text, "second") })
}
