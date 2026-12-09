package transport

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	anthropicconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/anthropicmessages/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// messagesClient returns a client of the Messages wire on a route of a kind of its own at a loopback address nothing is sent to, with the
// settings of a fresh profile that caches no prompt, so the bodies carry no cache markers
func messagesClient(t *testing.T, spec provider.Spec) *client {
	t.Helper()
	dir := t.TempDir()
	cfg := config.New(filepath.Join(dir, "icebath"))
	providers := provider.New(cfg)
	wires := transport.New(cfg)
	catalog := models.New(cfg, &providers.Registry)
	anthropicconfig.Register(cfg)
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
	r := &registrant{config: cfg, providers: &providers.Registry, models: catalog, registry: &wires.Registry,
		rejected: &rejections{dir: filepath.Join(dir, "cache"), sessions: map[string]map[string]bool{}}}
	route := provider.Route{Provider: "provider-a", Spec: spec.Name, Model: "model-a", BaseURL: "http://127.0.0.1:9", APIKey: "key-a",
		Mode: provider.ModeAnthropicMessages, Resolved: &spec}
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
	"parameters": map[string]any{"type": "object", "properties": map[string]any{"word": map[string]any{"type": "string"}},
		"required": []any{"word"}}}}}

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

// The tool history as blocks, which the API takes with tools
const historyBlocks = `[
	{"role": "user", "content": "Define ice."},
	{"role": "assistant", "content": [{"type": "text", "text": "Looking it up."},
		{"type": "tool_use", "id": "call_1", "name": "lookup", "input": {"word": "ice"}}]},
	{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "call_1", "content": "Frozen water."}]}
]`

// The tool history as text, upstream tool_history_for_request's form, with the empty user message after it
const historyText = `[
	{"role": "user", "content": "Define ice."},
	{"role": "assistant", "content": [{"type": "text", "text": "Looking it up.\n[Tool calls:\n  lookup({\"word\":\"ice\"})\n]"},
		{"type": "text", "text": "[Tool result call_1]: Frozen water."}]},
	{"role": "user", "content": "(empty message)"}
]`

// TestNoneKeepsTheToolsAndTheirHistory checks that a request that chooses none sends the API's none choice with its tools, so its tool
// history goes as blocks the API takes, where dropping the tools left tool_use and tool_result blocks in a request without tools.
func TestNoneKeepsTheToolsAndTheirHistory(t *testing.T) {
	c := messagesClient(t, provider.Spec{Name: "kind-a"})
	for _, given := range []any{"none", map[string]any{"type": "none"}} {
		body := c.bodyOf(t, &provider.Request{Model: "model-a", Messages: toolHistory(), Tools: lookup,
			Extra: map[string]any{"tool_choice": given}}, provider.Facts{})
		sameJSON(t, "tool choice", body["tool_choice"], `{"type": "none"}`)
		sameJSON(t, "messages", body["messages"], historyBlocks)
		sameJSON(t, "system", body["system"], `"Answer briefly."`)
		if tools, _ := body["tools"].([]any); len(tools) != 1 || tools[0].(map[string]any)["name"] != "lookup" {
			t.Errorf("the tools sent are %v", body["tools"])
		}
	}
}

// TestNoneWhereTheEndpointRefusedItGoesWithoutTools checks that once a refusal taught that the endpoint changes or drops the none choice, a
// request that chooses none goes without tools and without a tool choice, its tool history as text, as upstream sends it; and that a
// lesson that lets none through leaves the none choice with its tools.
func TestNoneWhereTheEndpointRefusedItGoesWithoutTools(t *testing.T) {
	c := messagesClient(t, provider.Spec{Name: "kind-a"})
	request := &provider.Request{Model: "model-a", Messages: toolHistory(), Tools: lookup, Extra: map[string]any{"tool_choice": "none"}}
	for _, lesson := range [][2]string{{"tool_choice.type", provider.RemedyDrop}, {"tool_choice", provider.RemedyDrop},
		{"tool_choice.type", provider.OneOf("auto", "any", "tool")}} {
		facts := provider.Facts{}
		facts.Refuse(lesson[0], lesson[1])
		body := c.bodyOf(t, request, facts)
		if _, sent := body["tools"]; sent {
			t.Errorf("with the lesson %v the tools went: %v", lesson, body["tools"])
		}
		if _, sent := body["tool_choice"]; sent {
			t.Errorf("with the lesson %v the tool choice went: %v", lesson, body["tool_choice"])
		}
		sameJSON(t, "messages", body["messages"], historyText)
	}
	facts := provider.Facts{}
	facts.Refuse("tool_choice.type", provider.OneOf("auto", "none"))
	body := c.bodyOf(t, request, facts)
	sameJSON(t, "tool choice", body["tool_choice"], `{"type": "none"}`)
	sameJSON(t, "messages", body["messages"], historyBlocks)
}

// TestToollessRequestsSendHistoryAsText checks that a request that sends no tools, because it offers none or because the model takes none,
// carries its tool history as text and no tool choice, whatever choice its fields ask.
func TestToollessRequestsSendHistoryAsText(t *testing.T) {
	c := messagesClient(t, provider.Spec{Name: "kind-a"})
	cases := []struct {
		tools []map[string]any
		facts provider.Facts
	}{{nil, provider.Facts{}}, {lookup, provider.Facts{Tools: provider.No}}}
	for _, given := range cases {
		body := c.bodyOf(t, &provider.Request{Model: "model-a", Messages: toolHistory(), Tools: given.tools,
			Extra: map[string]any{"tool_choice": "required"}}, given.facts)
		_, tools := body["tools"]
		_, chosen := body["tool_choice"]
		if tools || chosen {
			t.Errorf("a request without tools sent the tools %v and the tool choice %v", body["tools"], body["tool_choice"])
		}
		sameJSON(t, "messages", body["messages"], historyText)
	}
	plain := []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Define ice."},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Frozen water."}, {Role: sessionsv1.Role_ROLE_USER, Text: "And snow?"}}
	body := c.bodyOf(t, &provider.Request{Model: "model-a", Messages: plain}, provider.Facts{})
	sameJSON(t, "messages", body["messages"], `[{"role": "user", "content": "Define ice."},
		{"role": "assistant", "content": [{"type": "text", "text": "Frozen water."}]}, {"role": "user", "content": "And snow?"}]`)
}

// TestToolChoicesGoInTheAPIsShape checks each tool choice a request may ask, in the OpenAI shape or the API's own, at the top of its fields
// or in extra_body, against the tool_choice the request sends with its tools: a forced tool under the alias of a name the kind reserves.
func TestToolChoicesGoInTheAPIsShape(t *testing.T) {
	c := messagesClient(t, provider.Spec{Name: "kind-a", ReservedTools: []string{"lookup"}})
	for _, check := range []struct {
		extra map[string]any
		want  string
	}{
		{nil, `{"type": "auto"}`},
		{map[string]any{"tool_choice": "auto"}, `{"type": "auto"}`},
		{map[string]any{"tool_choice": "required"}, `{"type": "any"}`},
		{map[string]any{"tool_choice": map[string]any{"type": "any", "disable_parallel_tool_use": true}},
			`{"type": "any", "disable_parallel_tool_use": true}`},
		{map[string]any{"tool_choice": map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}},
			`{"type": "tool", "name": "icebath_lookup"}`},
		{map[string]any{"tool_choice": map[string]any{"type": "tool", "name": "lookup"}}, `{"type": "tool", "name": "icebath_lookup"}`},
		{map[string]any{"tool_choice": "lookup"}, `{"type": "tool", "name": "icebath_lookup"}`},
		{map[string]any{"extra_body": map[string]any{"tool_choice": "required"}}, `{"type": "any"}`},
		{map[string]any{"tool_choice": "required", "extra_body": map[string]any{"tool_choice": "none"}}, `{"type": "any"}`},
	} {
		body := c.bodyOf(t, &provider.Request{Model: "model-a", Messages: toolHistory(), Tools: lookup, Extra: check.extra},
			provider.Facts{})
		sameJSON(t, "tool choice", body["tool_choice"], check.want)
		if tools, _ := body["tools"].([]any); len(tools) != 1 || tools[0].(map[string]any)["name"] != "icebath_lookup" {
			t.Errorf("with the fields %v the tools sent are %v", check.extra, body["tools"])
		}
		sameJSON(t, "messages", body["messages"], historyBlocks)
	}
}

// TestToolHistoryAsTextReadsEveryPart checks the text of tool history as upstream _text_of writes it: each part of a result on a line of
// its own, a note for a part that holds no text, a call without a name or arguments, and a conversation that does not end in tool history
// getting no empty user message.
func TestToolHistoryAsTextReadsEveryPart(t *testing.T) {
	given := []map[string]any{
		{"role": "user", "content": "Show the chart."},
		{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{"id": "call_2", "type": "function",
			"function": map[string]any{}}}, "anthropic_content_blocks": []any{map[string]any{"type": "tool_use", "id": "call_2"}}},
		{"role": "tool", "tool_call_id": "call_2", "content": []any{map[string]any{"type": "text", "text": "Drawn."},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAAA"}}}},
		{"role": "assistant", "content": "Here it is."},
	}
	sameJSON(t, "messages", toolless(given), `[
		{"role": "user", "content": "Show the chart."},
		{"role": "assistant", "content": "[Tool calls:\n  tool()\n]"},
		{"role": "assistant", "content": "[Tool result call_2]: Drawn.\n[non-text content]"},
		{"role": "assistant", "content": "Here it is."}
	]`)
	if _, kept := given[1]["tool_calls"]; !kept {
		t.Error("writing the history as text changed the messages given")
	}
	plain := []map[string]any{{"role": "user", "content": "Hi."}}
	if out := toolless(plain); len(out) != 1 || out[0]["content"] != "Hi." {
		t.Errorf("messages without tool history came back as %v", out)
	}
}
