package transport

import (
	"encoding/json"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// chatSent builds a recorded chat completions request for tests.
func chatSent(body string) *provider.Sent {
	return &provider.Sent{Mode: provider.ModeChatCompletions, Body: []byte(body), Attempt: transport.Attempted(provider.ModeChatCompletions, []byte(body))}
}

// Requests with a reasoning budget are excluded from replay because the budget must exceed the output cap and providers key caches on it.
func TestAChatBodyWithAThinkingBudgetIsNeverReplayed(t *testing.T) {
	t.Parallel()
	c := &client{route: provider.Route{Provider: "acme", Model: "acme/fast-1", Mode: provider.ModeChatCompletions}}
	for _, refused := range []struct {
		name string
		sent *provider.Sent
		cap  int
	}{
		{"top-level thinking budget", chatSent(`{"model":"acme/fast-1","thinking":{"type":"enabled","budget_tokens":2048},"max_tokens":4096}`), 16},
		{"extra_body thinking budget", chatSent(`{"model":"acme/fast-1","extra_body":{"thinking":{"type":"enabled","budget_tokens":2048}}}`), 16},
		{"thinking budget below cap", chatSent(`{"model":"acme/fast-1","thinking":{"type":"enabled","budget_tokens":2}}`), 4096},
		{"non-object JSON body", chatSent(`["acme"]`), 16},
		{"zero cap", chatSent(`{"model":"acme/fast-1"}`), 0},
		{"different API mode", &provider.Sent{Mode: provider.ModeAnthropicMessages, Body: []byte(`{"model":"acme/fast-1"}`)}, 16},
		{"nil attempt", nil, 16},
	} {
		if c.Bounds(refused.sent, refused.cap) {
			t.Errorf("%s: Bounds() = true at cap %d, want false", refused.name, refused.cap)
		}
	}
	for _, body := range []string{
		`{"model":"acme/fast-1","max_tokens":4096}`,
		`{"model":"acme/fast-1","thinking":{"type":"disabled"}}`,
	} {
		if !c.Bounds(chatSent(body), 1) {
			t.Errorf("%s: Bounds() = false, want true", body)
		}
	}
}

// Bounded bodies replay only when an accepted output cap field remains active after applying model refusals.
func TestTheCapIsHeldOnlyInAFieldTheModelTakes(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, recorded, field string
		refused               map[string]string
		held                  bool
		want                  string
	}{
		{"max_tokens accepted", `{"max_tokens":4096}`, "", nil, true, `{"max_tokens":16}`},
		{"spec max_completion_tokens", `{}`, "max_completion_tokens", nil, true, `{"max_completion_tokens":16}`},
		{"max_tokens renamed", `{"max_tokens":4096}`, "", map[string]string{"max_tokens": provider.Rename("max_completion_tokens")},
			true, `{"max_completion_tokens":16}`},
		{"max_tokens dropped", `{"max_tokens":4096}`, "", map[string]string{"max_tokens": provider.RemedyDrop}, false, `{}`},
		{"one of two cap fields dropped", `{"max_tokens":1,"max_completion_tokens":2}`, "", map[string]string{"max_tokens": provider.RemedyDrop},
			true, `{"max_completion_tokens":16}`},
		{"unsupported cap field", `{}`, "max_output_tokens", nil, false, `{"max_output_tokens":16}`},
	} {
		var body map[string]any
		if !transport.Exact([]byte(c.recorded), &body) {
			t.Fatalf("%s: invalid JSON object", c.name)
		}
		transport.BoundedChat(body, 16, c.field)
		if held := capHeld(body, provider.Facts{Refused: c.refused}); held != c.held {
			t.Errorf("%s: capHeld = %v, want %v", c.name, held, c.held)
		}
		if got, _ := json.Marshal(body); string(got) != c.want {
			t.Errorf("%s: body = %s, want %s", c.name, got, c.want)
		}
	}
}
