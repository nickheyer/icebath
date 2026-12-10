package transport

import (
	"encoding/json"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// The attempt a chat completions body was sent as, recorded as Send records it
func chatSent(body string) *provider.Sent {
	return &provider.Sent{Mode: provider.ModeChatCompletions, Body: []byte(body), Attempt: transport.Attempted(provider.ModeChatCompletions, []byte(body))}
}

// A chat body that asks a reasoning budget, at its top or in its extra_body, is never replayed: the budget must stay above the output cap
// and the provider keys its cache on it, so no small cap can keep it warm. A body without one, a JSON object, goes at a cap of 1 or more
func TestAChatBodyWithAThinkingBudgetIsNeverReplayed(t *testing.T) {
	t.Parallel()
	c := &client{route: provider.Route{Provider: "acme", Model: "acme/fast-1", Mode: provider.ModeChatCompletions}}
	for _, refused := range []struct {
		name string
		sent *provider.Sent
		cap  int
	}{
		{"a budget at the top", chatSent(`{"model":"acme/fast-1","thinking":{"type":"enabled","budget_tokens":2048},"max_tokens":4096}`), 16},
		{"a budget in the extra body", chatSent(`{"model":"acme/fast-1","extra_body":{"thinking":{"type":"enabled","budget_tokens":2048}}}`), 16},
		{"a budget asked with a cap above it", chatSent(`{"model":"acme/fast-1","thinking":{"type":"enabled","budget_tokens":2}}`), 4096},
		{"a body that is no JSON object", chatSent(`["acme"]`), 16},
		{"a cap of 0", chatSent(`{"model":"acme/fast-1"}`), 0},
		{"an attempt of another API", &provider.Sent{Mode: provider.ModeAnthropicMessages, Body: []byte(`{"model":"acme/fast-1"}`)}, 16},
		{"no attempt", nil, 16},
	} {
		if c.Bounds(refused.sent, refused.cap) {
			t.Errorf("%s is replayed at a cap of %d", refused.name, refused.cap)
		}
	}
	for _, body := range []string{
		`{"model":"acme/fast-1","max_tokens":4096}`,
		`{"model":"acme/fast-1","thinking":{"type":"disabled"}}`,
	} {
		if !c.Bounds(chatSent(body), 1) {
			t.Errorf("%s is not replayed", body)
		}
	}
}

// A bounded body is replayed only while a field the model takes holds the cap: a field nothing refused, or one a refusal taught to send
// under another name. A cap field the model refused outright, or a cap in a field no chat model is known to take, leaves the output
// unbounded, so the replay is refused
func TestTheCapIsHeldOnlyInAFieldTheModelTakes(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, recorded, field string
		refused               map[string]string
		held                  bool
		want                  string
	}{
		{"max_tokens nothing refused", `{"max_tokens":4096}`, "", nil, true, `{"max_tokens":16}`},
		{"max_completion_tokens of the kind", `{}`, "max_completion_tokens", nil, true, `{"max_completion_tokens":16}`},
		{"max_tokens renamed by a refusal", `{"max_tokens":4096}`, "", map[string]string{"max_tokens": provider.Rename("max_completion_tokens")},
			true, `{"max_completion_tokens":16}`},
		{"max_tokens dropped by a refusal", `{"max_tokens":4096}`, "", map[string]string{"max_tokens": provider.RemedyDrop}, false, `{}`},
		{"one of two fields dropped", `{"max_tokens":1,"max_completion_tokens":2}`, "", map[string]string{"max_tokens": provider.RemedyDrop},
			true, `{"max_completion_tokens":16}`},
		{"a field no chat model is known to take", `{}`, "max_output_tokens", nil, false, `{"max_output_tokens":16}`},
	} {
		var body map[string]any
		if !transport.Exact([]byte(c.recorded), &body) {
			t.Fatalf("%s: no JSON object", c.name)
		}
		transport.BoundedChat(body, 16, c.field)
		if held := capHeld(body, provider.Facts{Refused: c.refused}); held != c.held {
			t.Errorf("%s: the cap is held %v, want %v", c.name, held, c.held)
		}
		if got, _ := json.Marshal(body); string(got) != c.want {
			t.Errorf("%s: the body sent is %s, want %s", c.name, got, c.want)
		}
	}
}
