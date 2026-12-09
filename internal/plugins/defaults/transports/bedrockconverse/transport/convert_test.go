package transport

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// converseClient returns a client of the Converse wire on a route of a kind of its own at the address, sent with a key and signed by
// nothing, with the settings of a fresh profile that caches no prompt, so the bodies carry no cachePoint markers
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

// bodyOf returns the body the client builds for the request from the facts, with no lesson of a models host
func (c *client) bodyOf(t *testing.T, request *provider.Request, facts provider.Facts) map[string]any {
	t.Helper()
	known := transport.Know(t.Context(), nil, c.r.config, c.route, request.Model)
	known.Facts = facts
	known.Facts.ID = request.Model
	p, err := c.prepare(t.Context(), request, known)
	if err != nil {
		t.Fatalf("the request could not be built: %v", err)
	}
	return p.body
}

// sameJSON fails the test when the value, written as JSON, is not the JSON wanted, both compared as decoded data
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
		t.Fatalf("the wanted %s is no JSON: %v", what, err)
	}
	if !reflect.DeepEqual(got, expected) {
		t.Errorf("the %s is\n%s\nwant\n%s", what, data, want)
	}
}

// lookup is one tool in the form provider.Request takes
var lookup = []map[string]any{{"type": "function", "function": map[string]any{"name": "lookup", "description": "Looks a word up",
	"parameters": map[string]any{"type": "object", "properties": map[string]any{"word": map[string]any{"type": "string"}}}}}}

// The lookup tool as Converse takes it, under the name given
func lookupSpec(name string) string {
	return `{"toolSpec": {"name": "` + name + `", "description": "Looks a word up",
		"inputSchema": {"json": {"type": "object", "properties": {"word": {"type": "string"}}}}}}`
}

// toolHistory is a conversation that called a tool and ends with its result
func toolHistory() []*sessionsv1.Message {
	return []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_SYSTEM, Text: "Answer briefly."},
		{Role: sessionsv1.Role_ROLE_USER, Text: "Define ice."},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Looking it up.", ToolCalls: []*sessionsv1.ToolCall{{Id: "call_1", Name: "lookup",
			Arguments: `{"word":"ice"}`}}},
		{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "call_1", Text: "Frozen water."},
	}
}

// The tool history as blocks, which Converse takes with a toolConfig
const historyBlocks = `[
	{"role": "user", "content": [{"text": "Define ice."}]},
	{"role": "assistant", "content": [{"text": "Looking it up."},
		{"toolUse": {"toolUseId": "call_1", "name": "lookup", "input": {"word": "ice"}}}]},
	{"role": "user", "content": [{"toolResult": {"toolUseId": "call_1", "content": [{"text": "Frozen water."}]}}]}
]`

// The tool history as text, upstream tool_history_for_request's form, with the user turn Converse needs last
const historyText = `[
	{"role": "user", "content": [{"text": "Define ice."}]},
	{"role": "assistant", "content": [{"text": "Looking it up.\n[Tool calls:\n  lookup({\"word\":\"ice\"})\n]"},
		{"text": "[Tool result call_1]: Frozen water."}]},
	{"role": "user", "content": [{"text": "(empty)"}]}
]`

// TestToolChoicesGoInTheToolConfig checks each tool choice a request's fields may ask, in the OpenAI shape, the Anthropic Messages shape
// or Converse's own, against the toolConfig.toolChoice the request sends with its tools, a forced tool under the alias of a name the kind
// reserves, and that no tool_choice field reaches the body, which Converse refuses.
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
			t.Errorf("the choice %v reached the body as tool_choice: %v", check.choice, body["tool_choice"])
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

// TestNoneGoesWithoutTools checks that a request that chooses none, which Converse has no choice for, goes without its toolConfig, its
// tool history as text, as upstream sends a request without tools.
func TestNoneGoesWithoutTools(t *testing.T) {
	c := converseClient(t, "http://127.0.0.1:9", provider.Spec{Name: "kind-a"})
	for _, choice := range []any{"none", map[string]any{"type": "none"}} {
		body := c.bodyOf(t, &provider.Request{Model: "model-a", Messages: toolHistory(), Tools: lookup,
			Extra: map[string]any{"tool_choice": choice}}, provider.Facts{})
		_, config := body["toolConfig"]
		_, leaked := body["tool_choice"]
		if config || leaked {
			t.Errorf("a request that chose none sent the toolConfig %v and the tool_choice %v", body["toolConfig"], body["tool_choice"])
		}
		sameJSON(t, "messages", body["messages"], historyText)
	}
}

// TestToollessRequestsSendHistoryAsText checks that a request without tools, or with tools a model that takes none, carries its tool
// history as text, since Converse refuses toolUse and toolResult blocks without a toolConfig.
func TestToollessRequestsSendHistoryAsText(t *testing.T) {
	c := converseClient(t, "http://127.0.0.1:9", provider.Spec{Name: "kind-a"})
	for _, given := range []struct {
		tools []map[string]any
		facts provider.Facts
	}{{nil, provider.Facts{}}, {lookup, provider.Facts{Tools: provider.No}}} {
		body := c.bodyOf(t, &provider.Request{Model: "model-a", Messages: toolHistory(), Tools: given.tools,
			Extra: map[string]any{"tool_choice": "required"}}, given.facts)
		if _, config := body["toolConfig"]; config {
			t.Errorf("a request without tools sent the toolConfig %v", body["toolConfig"])
		}
		sameJSON(t, "messages", body["messages"], historyText)
	}
}

// TestToolHistoryAsTextNotesWhatIsNoText checks the text of a tool result with media and of a call without a name, as upstream _text_of and
// tool_history_for_request write them, and that the reasoning of a turn with calls stays before its text.
func TestToolHistoryAsTextNotesWhatIsNoText(t *testing.T) {
	result := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "call_2", Text: "Drawn.",
		Media: []*sessionsv1.Media{{MimeType: "image/png", Data: []byte{1}}}}
	if got := resultText(result); got != "[Tool result call_2]: Drawn.\n[non-text content]" {
		t.Errorf("the tool result reads %q", got)
	}
	turn := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call_2"}}}
	blocks := []any{reasoningText("Draw it first.", "sig-a"), textBlock("ignored"), toolUse("call_2", "", map[string]any{})}
	sameJSON(t, "turn", calledText(blocks, turn), `[{"reasoningContent": {"reasoningText": {"text": "Draw it first.", "signature": "sig-a"}}},
		{"text": "[Tool calls:\n  tool()\n]"}]`)
	if len(blocks) != 3 {
		t.Error("writing the calls as text changed the blocks given")
	}
}
