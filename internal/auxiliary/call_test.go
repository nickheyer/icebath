package auxiliary

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// fakeWire is a test transport that records requests, runs during if set, and returns queued replies.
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

// fakeCall implements provider.Client using fakeWire.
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
		return nil, errors.New("test wire has no replies left")
	}
	reply := c.wire.replies[0]
	c.wire.replies = c.wire.replies[1:]
	return reply, nil
}

// mainRoute is the default test main model route.
var mainRoute = provider.Route{Provider: "provider-a", Model: "model-a", Mode: provider.ModeChatCompletions}

// lookup is a sample tool definition in provider.Request format.
var lookup = []map[string]any{{"type": "function", "function": map[string]any{"name": "lookup", "description": "Look up a word",
	"parameters": map[string]any{"type": "object", "properties": map[string]any{"word": map[string]any{"type": "string"}},
		"required": []any{"word"}}}}}

// settled creates a loaded test config in a temporary directory using the default profile.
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

// helperClient creates a test Client wired to fakeWire with the given replies.
func helperClient(cfg *config.Config, tasks *Registry, replies ...*provider.Response) (*Client, *fakeWire) {
	wire := &fakeWire{replies: replies}
	wires := &transport.Registry{}
	wires.Register(wire)
	return &Client{Tasks: tasks, Config: cfg, Providers: &provider.Registry{}, Transports: wires, Main: mainRoute}, wire
}

// hosted returns a Registry backed by an Auxiliary host and model catalog for learning tests.
func hosted(cfg *config.Config, providers *provider.Registry) (*Registry, *models.Models) {
	catalog := models.New(cfg, providers)
	a := &Auxiliary{models: catalog, spent: tallies{kept: map[tallyKey]*tally{}}, learning: newLearning(), providers: providers}
	a.Registry.host = a
	return &a.Registry, catalog
}

// TestToolsReachTheProvider verifies that request tools are forwarded, tool calls and serving model
// are preserved in the answer, and responses with tool calls keep Text empty instead of falling back to reasoning.
func TestToolsReachTheProvider(t *testing.T) {
	cfg := settled(t, nil)
	reply := &provider.Response{FinishReason: "tool_calls", Model: "vendor/model-b", Message: &sessionsv1.Message{
		Role: sessionsv1.Role_ROLE_ASSISTANT, Reasoning: "The word needs a lookup.",
		ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "lookup", Arguments: `{"word": "ice"}`}}}}
	client, wire := helperClient(cfg, &Registry{}, reply)
	answer, err := client.Ask(t.Context(), Request{Task: "mcp", Messages: Prompt("", "Define ice."), Tools: lookup})
	if err != nil {
		t.Fatalf("call failed: %v", err)
	}
	if len(wire.asked) != 1 || len(wire.asked[0].Tools) != 1 {
		t.Fatalf("expected 1 request with 1 tool, got %d requests: %v", len(wire.asked), wire.asked)
	}
	function, _ := wire.asked[0].Tools[0]["function"].(map[string]any)
	if function["name"] != "lookup" || function["description"] != "Look up a word" || function["parameters"] == nil {
		t.Errorf("unexpected tool sent to provider: %v", wire.asked[0].Tools[0])
	}
	if len(answer.Calls) != 1 || answer.Calls[0].GetId() != "call-1" || answer.Calls[0].GetName() != "lookup" ||
		answer.Calls[0].GetArguments() != `{"word": "ice"}` {
		t.Errorf("unexpected answer calls: %v", answer.Calls)
	}
	if answer.Text != "" || answer.Finish != "tool_calls" || answer.Model != "vendor/model-b" || answer.Route.Model != "model-a" {
		t.Errorf("unexpected answer fields: text=%q finish=%q model=%q route.Model=%q", answer.Text, answer.Finish, answer.Model, answer.Route.Model)
	}
}

// TestCallsWithoutToolsKeepTheirAnswers verifies that toolless requests omit tools and fall back to reasoning text when Text is empty.
func TestCallsWithoutToolsKeepTheirAnswers(t *testing.T) {
	cfg := settled(t, nil)
	reply := &provider.Response{FinishReason: "stop", Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT,
		Reasoning: "Ice is frozen water."}}
	client, wire := helperClient(cfg, &Registry{}, reply)
	answer, err := client.Ask(t.Context(), Request{Task: "mcp", Messages: Prompt("", "Define ice.")})
	if err != nil {
		t.Fatalf("call failed: %v", err)
	}
	if len(wire.asked) != 1 || wire.asked[0].Tools != nil {
		t.Fatalf("expected 1 request with nil tools, got %d requests: %v", len(wire.asked), wire.asked)
	}
	if answer.Text != "Ice is frozen water." || len(answer.Calls) != 0 || answer.Model != "" {
		t.Errorf("unexpected answer: text=%q calls=%v model=%q", answer.Text, answer.Calls, answer.Model)
	}
}

// TestToolsRefusedWhereTheModelHasNone verifies that requests with tools skip models known to lack tool support
// and trigger model fallback, while toolless requests still succeed on the same route.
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
		t.Fatalf("expected noTools error, got %v", err)
	}
	if reason := fallbackReason(err, false); reason != reasonModel {
		t.Errorf("fallbackReason = %q, want %q", reason, reasonModel)
	}
	if len(wire.asked) != 0 {
		t.Fatalf("expected 0 provider requests, got %d", len(wire.asked))
	}
	answer, err := client.Ask(t.Context(), Request{Task: "mcp", Messages: Prompt("", "Define ice.")})
	if err != nil || answer.Text != "Frozen water." || len(wire.asked) != 1 {
		t.Errorf("toolless call failed: text=%q err=%v requests=%d", answer.Text, err, len(wire.asked))
	}
}

// TestToolsDroppedDuringTheCallAreRefused verifies that calls fail with noTools when the transport learns mid-call
// that the model lacks tool support.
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
		t.Fatalf("expected noTools after 1 request, got err=%v requests=%d", err, len(wire.asked))
	}
}

// TestToolCallsSkipTheSchema verifies that intermediate tool-call replies bypass structured-output repair
// while final answers still validate against the schema.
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
		t.Fatalf("tool call turn failed: calls=%v err=%v requests=%d", answer.Calls, err, len(wire.asked))
	}
	answer, err = client.Ask(t.Context(), Request{Task: "mcp", Messages: Prompt("", "Sort the issue."), Tools: lookup, Format: format})
	if err != nil || answer.Text != `{"verdict": "bug", "score": 7}` || len(answer.Calls) != 0 {
		t.Errorf("final turn failed: text=%q err=%v", answer.Text, err)
	}
}

// heard is a test hook listener that records events for a hook point.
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

// TestHooksHearTheToolCount verifies that pre_auxiliary_call includes tool_count matching the request tools.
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
	spell := map[string]any{"type": "function", "function": map[string]any{"name": "spell", "description": "Spell out a word",
		"parameters": map[string]any{"type": "object", "properties": map[string]any{}}}}
	tools := []map[string]any{lookup[0], spell}
	if _, err := client.Ask(t.Context(), Request{Task: "mcp", Messages: Prompt("", "Define ice."), Tools: tools}); err != nil {
		t.Fatalf("call with tools failed: %v", err)
	}
	if _, err := client.Ask(t.Context(), Request{Task: "mcp", Messages: Prompt("", "Define ice.")}); err != nil {
		t.Fatalf("call without tools failed: %v", err)
	}
	if len(wire.asked) != 2 || len(wire.asked[0].Tools) != 2 {
		t.Fatalf("expected 2 requests (first with 2 tools), got %d requests (%d tools)", len(wire.asked), len(wire.asked[0].Tools))
	}
	listener.mu.Lock()
	defer listener.mu.Unlock()
	if len(listener.events) != 2 {
		t.Fatalf("pre_auxiliary_call fired %d times, want 2", len(listener.events))
	}
	for i, want := range []int{2, 0} {
		event, ok := listener.events[i].(hooks.AuxRequest)
		if !ok {
			t.Fatalf("pre_auxiliary_call %d got event %T", i, listener.events[i])
		}
		if payload := hooks.Payload(event); event.Tools != want || payload["tool_count"] != float64(want) {
			t.Errorf("pre_auxiliary_call %d tool_count = %d (payload %v), want %d", i, event.Tools, payload["tool_count"], want)
		}
	}
}
