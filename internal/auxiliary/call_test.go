package auxiliary

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// fakeWire is a helper model wire for the tests. It keeps each request it gets, runs during while the request streams, and answers with
// the next reply in its list
type fakeWire struct {
	mu      sync.Mutex
	asked   []*provider.Request
	replies []*provider.Response
	during  func()
}

func (w *fakeWire) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
		return &fakeCall{wire: w, route: route}, nil
	}}
}

// fakeCall is one client that the fake wire makes for a route
type fakeCall struct {
	wire  *fakeWire
	route provider.Route
}

func (c *fakeCall) Route() provider.Route { return c.route }

func (c *fakeCall) Stream(_ context.Context, request *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	c.wire.mu.Lock()
	defer c.wire.mu.Unlock()
	c.wire.asked = append(c.wire.asked, request)
	if c.wire.during != nil {
		c.wire.during()
	}
	if len(c.wire.replies) == 0 {
		return nil, errors.New("The test wire has no reply left.")
	}
	reply := c.wire.replies[0]
	c.wire.replies = c.wire.replies[1:]
	return reply, nil
}

// mainRoute is the session main model on the fake wire
var mainRoute = provider.Route{Provider: "provider-a", Model: "model-a", Mode: provider.ModeChatCompletions}

// lookup is one tool definition in the form that provider.Request takes
var lookup = []map[string]any{{"type": "function", "function": map[string]any{"name": "lookup", "description": "Looks a word up",
	"parameters": map[string]any{"type": "object", "properties": map[string]any{"word": map[string]any{"type": "string"}},
		"required": []any{"word"}}}}}

// settled returns loaded settings in a temporary folder on the default profile, after register adds its sections
func settled(t *testing.T, register func(cfg *config.Config)) *config.Config {
	t.Helper()
	cfg := config.New(t.TempDir())
	if register != nil {
		register(cfg)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

// helperClient returns a client with a main model that answers on a fake wire with the replies
func helperClient(cfg *config.Config, tasks *Registry, replies ...*provider.Response) (*Client, *fakeWire) {
	wire := &fakeWire{replies: replies}
	wires := &transport.Registry{}
	wires.Register(wire)
	return &Client{Tasks: tasks, Config: cfg, Providers: &provider.Registry{}, Transports: wires, Main: mainRoute}, wire
}

// hosted returns a task registry with a host that keeps the model facts, so the calls read and learn them
func hosted(cfg *config.Config, providers *provider.Registry) (*Registry, *models.Models) {
	catalog := models.New(cfg, providers)
	a := &Auxiliary{models: catalog, spent: tallies{kept: map[tallyKey]*tally{}}, learning: newLearning(), providers: providers}
	a.Registry.host = a
	return &a.Registry, catalog
}

// TestToolsReachTheProvider checks that the tools in a request reach the provider request, that the tool calls in the reply reach the
// answer with the model that served them, and that a reply with tool calls and no text keeps an empty text instead of the reasoning.
func TestToolsReachTheProvider(t *testing.T) {
	cfg := settled(t, nil)
	reply := &provider.Response{FinishReason: "tool_calls", Model: "vendor/model-b", Message: &sessionsv1.Message{
		Role: sessionsv1.Role_ROLE_ASSISTANT, Reasoning: "The word needs a lookup.",
		ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "lookup", Arguments: `{"word": "ice"}`}}}}
	client, wire := helperClient(cfg, &Registry{}, reply)
	answer, err := client.Ask(t.Context(), Request{Task: "mcp", Messages: Prompt("", "Define ice."), Tools: lookup})
	if err != nil {
		t.Fatalf("the call failed: %v", err)
	}
	if len(wire.asked) != 1 || len(wire.asked[0].Tools) != 1 {
		t.Fatalf("the provider got %d requests with the tools %v", len(wire.asked), wire.asked)
	}
	function, _ := wire.asked[0].Tools[0]["function"].(map[string]any)
	if function["name"] != "lookup" || function["description"] != "Looks a word up" || function["parameters"] == nil {
		t.Errorf("the provider got the tool %v", wire.asked[0].Tools[0])
	}
	if len(answer.Calls) != 1 || answer.Calls[0].GetId() != "call-1" || answer.Calls[0].GetName() != "lookup" ||
		answer.Calls[0].GetArguments() != `{"word": "ice"}` {
		t.Errorf("the answer has the calls %v", answer.Calls)
	}
	if answer.Text != "" || answer.Finish != "tool_calls" || answer.Model != "vendor/model-b" || answer.Route.Model != "model-a" {
		t.Errorf("the answer is %q, finish %q, model %q, route model %q", answer.Text, answer.Finish, answer.Model, answer.Route.Model)
	}
}

// TestCallsWithoutToolsKeepTheirAnswers checks that the provider request for a call without tools has no tools, and that a reply with
// only reasoning still answers with the reasoning.
func TestCallsWithoutToolsKeepTheirAnswers(t *testing.T) {
	cfg := settled(t, nil)
	reply := &provider.Response{FinishReason: "stop", Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT,
		Reasoning: "Ice is frozen water."}}
	client, wire := helperClient(cfg, &Registry{}, reply)
	answer, err := client.Ask(t.Context(), Request{Task: "mcp", Messages: Prompt("", "Define ice.")})
	if err != nil {
		t.Fatalf("the call failed: %v", err)
	}
	if len(wire.asked) != 1 || wire.asked[0].Tools != nil {
		t.Fatalf("the provider got %d requests with the tools %v", len(wire.asked), wire.asked)
	}
	if answer.Text != "Ice is frozen water." || len(answer.Calls) != 0 || answer.Model != "" {
		t.Errorf("the answer is %q with the calls %v and the model %q", answer.Text, answer.Calls, answer.Model)
	}
}

// TestToolsRefusedWhereTheModelHasNone checks that a call with tools never goes to a model that the provider refusals mark as having no
// tool support, that the refusal sends the call on to the next route, and that the same model still answers a call without tools.
func TestToolsRefusedWhereTheModelHasNone(t *testing.T) {
	providers := &provider.Registry{}
	var catalog *models.Models
	var tasks *Registry
	cfg := settled(t, func(cfg *config.Config) { tasks, catalog = hosted(cfg, providers) })
	catalog.Learn(cfg, mainRoute, func(learned *provider.Facts) { learned.Tools = provider.No })
	reply := &provider.Response{FinishReason: "stop", Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Frozen water."}}
	client, wire := helperClient(cfg, tasks, reply)
	_, err := client.Ask(t.Context(), Request{Task: "mcp", Messages: Prompt("", "Define ice."), Tools: lookup})
	var refusal *noTools
	if !errors.As(err, &refusal) || !strings.HasPrefix(err.Error(), "model-a on provider-a can't call tools") {
		t.Fatalf("a call with tools came to %v", err)
	}
	if reason := fallbackReason(err, false); reason != reasonModel {
		t.Errorf("the refusal falls back for %q, want %q", reason, reasonModel)
	}
	if len(wire.asked) != 0 {
		t.Fatalf("the provider got %d requests", len(wire.asked))
	}
	answer, err := client.Ask(t.Context(), Request{Task: "mcp", Messages: Prompt("", "Define ice.")})
	if err != nil || answer.Text != "Frozen water." || len(wire.asked) != 1 {
		t.Errorf("a call without tools came to %q, %v after %d requests", answer.Text, err, len(wire.asked))
	}
}

// TestToolsDroppedDuringTheCallAreRefused checks that a call refuses the answer when the transport learned during the call that the model
// has no tool support, because the transport then sent the call again without the tools.
func TestToolsDroppedDuringTheCallAreRefused(t *testing.T) {
	providers := &provider.Registry{}
	var catalog *models.Models
	var tasks *Registry
	cfg := settled(t, func(cfg *config.Config) { tasks, catalog = hosted(cfg, providers) })
	reply := &provider.Response{FinishReason: "stop", Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Frozen water."}}
	client, wire := helperClient(cfg, tasks, reply)
	wire.during = func() { catalog.Learn(cfg, mainRoute, func(learned *provider.Facts) { learned.Tools = provider.No }) }
	_, err := client.Ask(t.Context(), Request{Task: "mcp", Messages: Prompt("", "Define ice."), Tools: lookup})
	var refusal *noTools
	if !errors.As(err, &refusal) || len(wire.asked) != 1 {
		t.Fatalf("a call whose tools were dropped came to %v after %d requests", err, len(wire.asked))
	}
}

// TestToolCallsSkipTheSchema checks that a reply with tool calls to a request for structured output comes back unchanged, without a
// request to mend it, and that the final reply still has to fit the schema.
func TestToolCallsSkipTheSchema(t *testing.T) {
	cfg := settled(t, nil)
	calling := &provider.Response{FinishReason: "tool_calls", Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT,
		ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "lookup", Arguments: `{"word": "bug"}`}}}}
	final := &provider.Response{FinishReason: "stop", Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT,
		Text: `{"verdict": "bug", "score": 7}`}}
	client, wire := helperClient(cfg, &Registry{}, calling, final)
	format := &provider.Format{Name: "triage", Schema: verdict}
	answer, err := client.Ask(t.Context(), Request{Task: "mcp", Messages: Prompt("", "Sort the issue."), Tools: lookup, Format: format})
	if err != nil || len(answer.Calls) != 1 || len(wire.asked) != 1 {
		t.Fatalf("the tool calls came to %v, %v after %d requests", answer.Calls, err, len(wire.asked))
	}
	answer, err = client.Ask(t.Context(), Request{Task: "mcp", Messages: Prompt("", "Sort the issue."), Tools: lookup, Format: format})
	if err != nil || answer.Text != `{"verdict": "bug", "score": 7}` || len(answer.Calls) != 0 {
		t.Errorf("the final answer came to %q, %v", answer.Text, err)
	}
}

// heard is a hook registrant for the tests that keeps every event of its point
type heard struct {
	point  string
	mu     sync.Mutex
	events []hooks.Event
}

func (h *heard) Hooks(*config.Config) []hooks.Hook {
	return []hooks.Hook{{Point: h.point, Name: "test_hook[" + h.point + "]", Run: func(_ context.Context, event hooks.Event) (*hooks.Result, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.events = append(h.events, event)
		return nil, nil
	}}}
}

// TestHooksHearTheToolCount pins upstream agent/auxiliary_hooks.py pre(): the pre_auxiliary_call payload carries tool_count, the number of
// tools the call offers the model, and 0 for a call without tools.
func TestHooksHearTheToolCount(t *testing.T) {
	var points *hooks.Hooks
	cfg := settled(t, func(cfg *config.Config) { points = hooks.New(cfg) })
	listener := &heard{point: hooks.PreAuxiliaryCall}
	points.Register(listener)
	host := &Auxiliary{hooks: points, spent: tallies{kept: map[tallyKey]*tally{}}, learning: newLearning(), providers: &provider.Registry{}}
	host.Registry.host = host
	said := func(text string) *provider.Response {
		return &provider.Response{FinishReason: "stop", Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text}}
	}
	client, wire := helperClient(cfg, &host.Registry, said("Frozen water."), said("Cold."))
	spell := map[string]any{"type": "function", "function": map[string]any{"name": "spell", "description": "Spells a word out",
		"parameters": map[string]any{"type": "object", "properties": map[string]any{}}}}
	tools := []map[string]any{lookup[0], spell}
	if _, err := client.Ask(t.Context(), Request{Task: "mcp", Messages: Prompt("", "Define ice."), Tools: tools}); err != nil {
		t.Fatalf("the call with tools failed: %v", err)
	}
	if _, err := client.Ask(t.Context(), Request{Task: "mcp", Messages: Prompt("", "Define ice.")}); err != nil {
		t.Fatalf("the call without tools failed: %v", err)
	}
	if len(wire.asked) != 2 || len(wire.asked[0].Tools) != 2 {
		t.Fatalf("the provider got %d requests, the first with %d tools", len(wire.asked), len(wire.asked[0].Tools))
	}
	listener.mu.Lock()
	defer listener.mu.Unlock()
	if len(listener.events) != 2 {
		t.Fatalf("pre_auxiliary_call fired %d times, want 2", len(listener.events))
	}
	for i, want := range []int{2, 0} {
		event, ok := listener.events[i].(hooks.AuxRequest)
		if !ok {
			t.Fatalf("pre_auxiliary_call %d got the event %T", i, listener.events[i])
		}
		if payload := hooks.Payload(event); event.Tools != want || payload["tool_count"] != float64(want) {
			t.Errorf("pre_auxiliary_call %d carried the tool count %d, written %v; want %d", i, event.Tools, payload["tool_count"], want)
		}
	}
}
