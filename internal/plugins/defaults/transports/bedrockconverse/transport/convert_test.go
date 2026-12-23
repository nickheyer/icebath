package transport

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// converseClient creates a test Bedrock Converse client with prompt caching disabled.
func converseClient(t *testing.T, address string, spec provider.Spec) *client {
	t.Helper()
	dir := t.TempDir()
	cfg := config.New(filepath.Join(dir, "icebath"))
	providers := provider.New(cfg)
	transport.New(cfg)
	catalog := models.New(cfg, &providers.Registry)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Set(transportconfig.PromptCacheTTL, transportconfig.CacheOff); err != nil {
		t.Fatal(err)
	}
	r := &registrant{config: cfg, providers: &providers.Registry, models: catalog}
	route := provider.Route{Provider: "provider-a", Spec: spec.Name, Model: "model-a", BaseURL: address, APIKey: "key-a",
		Mode: provider.ModeBedrockConverse, Resolved: &spec}
	return &client{r: r, route: route}
}

// bodyOf builds a request body using explicit model facts.
func (c *client) bodyOf(t *testing.T, request *provider.Request, facts provider.Facts) map[string]any {
	t.Helper()
	known := transport.Know(t.Context(), nil, c.r.config, c.route, request.Model)
	known.Facts = facts
	known.Facts.ID = request.Model
	p, err := c.prepare(t.Context(), request, known)
	if err != nil {
		t.Fatalf("failed to build request: %v", err)
	}
	return p.body
}

// sameJSON compares value against the expected JSON string.
func sameJSON(t *testing.T, what string, value any, want string) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var got, expected any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatalf("invalid expected JSON for %s: %v", what, err)
	}
	if !reflect.DeepEqual(got, expected) {
		t.Errorf("%s mismatch:\n%s\nwant\n%s", what, data, want)
	}
}

// lookup is a sample tool definition.
var lookup = []map[string]any{{"type": "function", "function": map[string]any{"name": "lookup", "description": "Looks a word up",
	"parameters": map[string]any{"type": "object", "properties": map[string]any{"word": map[string]any{"type": "string"}}}}}}

// lookupSpec returns the expected Converse toolSpec JSON for name.
func lookupSpec(name string) string {
	return `{"toolSpec": {"name": "` + name + `", "description": "Looks a word up",
		"inputSchema": {"json": {"type": "object", "properties": {"word": {"type": "string"}}}}}}`
}

// toolHistory returns a conversation containing a tool call and result.
func toolHistory() []*sessionsv1.Message {
	return []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_SYSTEM, Text: "Answer briefly."},
		{Role: sessionsv1.Role_ROLE_USER, Text: "Define ice."},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Looking it up.", ToolCalls: []*sessionsv1.ToolCall{{Id: "call_1", Name: "lookup",
			Arguments: `{"word":"ice"}`}}},
		{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "call_1", Text: "Frozen water."},
	}
}

// historyBlocks is the expected block-encoded tool history.
const historyBlocks = `[
	{"role": "user", "content": [{"text": "Define ice."}]},
	{"role": "assistant", "content": [{"text": "Looking it up."},
		{"toolUse": {"toolUseId": "call_1", "name": "lookup", "input": {"word": "ice"}}}]},
	{"role": "user", "content": [{"toolResult": {"toolUseId": "call_1", "content": [{"text": "Frozen water."}]}}]}
]`

// historyText is the expected text-encoded tool history with a trailing user turn.
const historyText = `[
	{"role": "user", "content": [{"text": "Define ice."}]},
	{"role": "assistant", "content": [{"text": "Looking it up.\n[Tool calls:\n  lookup({\"word\":\"ice\"})\n]"},
		{"text": "[Tool result call_1]: Frozen water."}]},
	{"role": "user", "content": [{"text": "(empty)"}]}
]`

// TestToolChoicesGoInTheToolConfig verifies tool_choice mapping into toolConfig.toolChoice with reserved aliases and no top-level tool_choice field.
func TestToolChoicesGoInTheToolConfig(t *testing.T) {
	c := converseClient(t, "http://127.0.0.1:9", provider.Spec{Name: "kind-a", ReservedTools: []string{"lookup"}})
	for _, check := range []struct {
		choice any
		want   string
	}{
		{nil, ""},
		{"auto", `{"auto": {}}`},
		{map[string]any{"type": "auto"}, `{"auto": {}}`},
		{"required", `{"any": {}}`},
		{map[string]any{"type": "any"}, `{"any": {}}`},
		{map[string]any{"any": map[string]any{}}, `{"any": {}}`},
		{map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}, `{"tool": {"name": "icebath_lookup"}}`},
		{map[string]any{"type": "tool", "name": "lookup"}, `{"tool": {"name": "icebath_lookup"}}`},
		{map[string]any{"tool": map[string]any{"name": "lookup"}}, `{"tool": {"name": "icebath_lookup"}}`},
		{"lookup", `{"tool": {"name": "icebath_lookup"}}`},
	} {
		extra := map[string]any{"tool_choice": check.choice}
		body := c.bodyOf(t, &provider.Request{Model: "model-a", Messages: toolHistory(), Tools: lookup, Extra: extra}, provider.Facts{})
		if _, leaked := body["tool_choice"]; leaked {
			t.Errorf("choice %v leaked tool_choice into body: %v", check.choice, body["tool_choice"])
		}
		want := `{"tools": [` + lookupSpec("icebath_lookup") + `]}`
		if check.want != "" {
			want = `{"tools": [` + lookupSpec("icebath_lookup") + `], "toolChoice": ` + check.want + `}`
		}
		sameJSON(t, "toolConfig", body["toolConfig"], want)
		sameJSON(t, "messages", body["messages"], historyBlocks)
		sameJSON(t, "system", body["system"], `[{"text": "Answer briefly."}]`)
	}
}

// TestNoneGoesWithoutTools verifies that tool_choice="none" omits toolConfig and encodes tool history as text.
func TestNoneGoesWithoutTools(t *testing.T) {
	c := converseClient(t, "http://127.0.0.1:9", provider.Spec{Name: "kind-a"})
	for _, choice := range []any{"none", map[string]any{"type": "none"}} {
		body := c.bodyOf(t, &provider.Request{Model: "model-a", Messages: toolHistory(), Tools: lookup,
			Extra: map[string]any{"tool_choice": choice}}, provider.Facts{})
		_, config := body["toolConfig"]
		_, leaked := body["tool_choice"]
		if config || leaked {
			t.Errorf("tool_choice=none unexpectedly sent toolConfig=%v tool_choice=%v", body["toolConfig"], body["tool_choice"])
		}
		sameJSON(t, "messages", body["messages"], historyText)
	}
}

// TestToollessRequestsSendHistoryAsText verifies that requests without tools encode tool history as text.
func TestToollessRequestsSendHistoryAsText(t *testing.T) {
	c := converseClient(t, "http://127.0.0.1:9", provider.Spec{Name: "kind-a"})
	for _, given := range []struct {
		tools []map[string]any
		facts provider.Facts
	}{{nil, provider.Facts{}}, {lookup, provider.Facts{Tools: provider.No}}} {
		body := c.bodyOf(t, &provider.Request{Model: "model-a", Messages: toolHistory(), Tools: given.tools,
			Extra: map[string]any{"tool_choice": "required"}}, given.facts)
		if _, config := body["toolConfig"]; config {
			t.Errorf("toolless request unexpectedly sent toolConfig: %v", body["toolConfig"])
		}
		sameJSON(t, "messages", body["messages"], historyText)
	}
}

// TestToolHistoryAsTextNotesWhatIsNoText verifies text formatting for non-text tool results and unnamed calls while preserving reasoning.
func TestToolHistoryAsTextNotesWhatIsNoText(t *testing.T) {
	result := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "call_2", Text: "Drawn.",
		Media: []*sessionsv1.Media{{MimeType: "image/png", Data: []byte{1}}}}
	if got := resultText(result); got != "[Tool result call_2]: Drawn.\n[non-text content]" {
		t.Errorf("unexpected resultText: %q", got)
	}
	turn := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call_2"}}}
	blocks := []any{reasoningText("Draw it first.", "sig-a"), textBlock("ignored"), toolUse("call_2", "", map[string]any{})}
	sameJSON(t, "turn", calledText(blocks, turn), `[{"reasoningContent": {"reasoningText": {"text": "Draw it first.", "signature": "sig-a"}}},
		{"text": "[Tool calls:\n  tool()\n]"}]`)
	if len(blocks) != 3 {
		t.Error("calledText mutated input blocks")
	}
}
