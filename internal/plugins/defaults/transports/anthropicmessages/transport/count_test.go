package transport

import (
	"encoding/json"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// TestCountReadsTheRequestsToolChoice checks that the count of a request carries its tools, its tool choice and its messages exactly as the
// request sends them: the none choice with the tools and the history as blocks, or no tools, no tool choice and the history as text once
// the endpoint refused the none choice, and none of the fields that only shape a reply.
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
		t.Errorf("the count carries the output cap %v", count["max_tokens"])
	}
	refused := provider.Facts{}
	refused.Refuse("tool_choice.type", provider.RemedyDrop)
	count = counted(c.bodyOf(t, request, refused))
	_, tools := count["tools"]
	_, chosen := count["tool_choice"]
	if tools || chosen {
		t.Errorf("the count of a request without tools carries the tools %v and the tool choice %v", count["tools"], count["tool_choice"])
	}
	sameJSON(t, "counted messages", count["messages"], historyText)
}

// mustJSON returns the value written as JSON
func mustJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
