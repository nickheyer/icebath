package transport

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// TestCountSendsTheToolChoiceInTheToolConfig checks the count of a request at a loopback Bedrock: the converse fields it sends carry the
// tool choice in the toolConfig with the tools and the history as blocks, never a tool_choice field, and a request that chooses none is
// counted without tools, its history as text, as it is sent.
func TestCountSendsTheToolChoiceInTheToolConfig(t *testing.T) {
	var mu sync.Mutex
	var counted []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/model/model-a/count-tokens") {
			http.NotFound(w, r)
			return
		}
		data, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(data, &body); err != nil {
			http.Error(w, "the body is no JSON", http.StatusBadRequest)
			return
		}
		mu.Lock()
		counted = append(counted, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"inputTokens": 42}`))
	}))
	t.Cleanup(server.Close)
	c := converseClient(t, server.URL, provider.Spec{Name: "kind-a"})
	for _, choice := range []string{"required", "none"} {
		tokens, err := c.Count(t.Context(), &provider.Request{Model: "model-a", Messages: toolHistory(), Tools: lookup,
			Extra: map[string]any{"tool_choice": choice}})
		if err != nil || tokens != 42 {
			t.Fatalf("the count with the choice %s came to %d, %v", choice, tokens, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(counted) != 2 {
		t.Fatalf("Bedrock was asked %d counts, want 2", len(counted))
	}
	input, _ := counted[0]["input"].(map[string]any)
	converse, _ := input["converse"].(map[string]any)
	sameJSON(t, "counted toolConfig", converse["toolConfig"], `{"tools": [`+lookupSpec("lookup")+`], "toolChoice": {"any": {}}}`)
	sameJSON(t, "counted messages", converse["messages"], historyBlocks)
	sameJSON(t, "counted system", converse["system"], `[{"text": "Answer briefly."}]`)
	if _, leaked := converse["tool_choice"]; leaked {
		t.Errorf("the count carried a tool_choice field: %v", converse["tool_choice"])
	}
	input, _ = counted[1]["input"].(map[string]any)
	converse, _ = input["converse"].(map[string]any)
	if _, config := converse["toolConfig"]; config {
		t.Errorf("the count of a request that chose none carried the toolConfig %v", converse["toolConfig"])
	}
	sameJSON(t, "counted messages", converse["messages"], historyText)
}

// TestRefusedToolChoiceIsLeftToTheModel checks that Bedrock's refusal of a forced tool choice teaches the request to leave the choice to the
// model, which the next request then does with its tools still there, and that a refusal of a request without a tool choice teaches no
// such lesson.
func TestRefusedToolChoiceIsLeftToTheModel(t *testing.T) {
	c := converseClient(t, "http://127.0.0.1:9", provider.Spec{Name: "kind-a"})
	request := &provider.Request{Model: "model-a", Messages: toolHistory(), Tools: lookup, Extra: map[string]any{"tool_choice": "required"}}
	sent := c.bodyOf(t, request, provider.Facts{})
	failure := &provider.APIError{StatusCode: http.StatusBadRequest, Kind: provider.ErrInvalidRequest,
		Message: "ValidationException: This model doesn't support the toolConfig.toolChoice.any field. Remove toolConfig.toolChoice.any and try again."}
	lessons := readConverse(failure, sent, provider.Facts{})
	if len(lessons) != 1 || lessons[0] != (transport.Lesson{Field: fieldToolChoice, Remedy: provider.RemedyDrop}) {
		t.Fatalf("the refusal taught %v", lessons)
	}
	facts := provider.Facts{}
	facts.Refuse(lessons[0].Field, lessons[0].Remedy)
	sameJSON(t, "toolConfig", c.bodyOf(t, request, facts)["toolConfig"], `{"tools": [`+lookupSpec("lookup")+`]}`)
	unchosen := c.bodyOf(t, &provider.Request{Model: "model-a", Messages: toolHistory(), Tools: lookup}, provider.Facts{})
	if slices.Contains(readConverse(failure, unchosen, provider.Facts{}), transport.Lesson{Field: fieldToolChoice, Remedy: provider.RemedyDrop}) {
		t.Error("a refusal of a request without a tool choice taught to drop the tool choice")
	}
}
