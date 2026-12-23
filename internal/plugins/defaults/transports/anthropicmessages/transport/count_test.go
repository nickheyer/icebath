package transport

import (
	"encoding/json"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// TestCountReadsTheRequestsToolChoice verifies that counted preserves tools, tool_choice, and messages while omitting reply-only fields such as max_tokens.
func TestCountReadsTheRequestsToolChoice(t *testing.T) {
	c := messagesClient(t, provider.Spec{Name: "kind-a"})
	request := &provider.Request{Model: "model-a", Messages: toolHistory(), Tools: lookup, Extra: map[string]any{"tool_choice": "none"}}
	body := c.bodyOf(t, request, provider.Facts{})
	count := counted(body)
	sameJSON(t, "counted tool choice", count["tool_choice"], `{"type": "none"}`)
	sameJSON(t, "counted tools", count["tools"], mustJSON(t, body["tools"]))
	sameJSON(t, "counted messages", count["messages"], historyBlocks)
	sameJSON(t, "counted system", count["system"], `"Answer briefly."`)
	if _, capped := count["max_tokens"]; capped {
		t.Errorf("counted body unexpectedly included max_tokens: %v", count["max_tokens"])
	}
	refused := provider.Facts{}
	refused.Refuse("tool_choice.type", provider.RemedyDrop)
	count = counted(c.bodyOf(t, request, refused))
	_, tools := count["tools"]
	_, chosen := count["tool_choice"]
	if tools || chosen {
		t.Errorf("counted body without tools unexpectedly included tools=%v tool_choice=%v", count["tools"], count["tool_choice"])
	}
	sameJSON(t, "counted messages", count["messages"], historyText)
}

// mustJSON marshals value to JSON.
func mustJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
