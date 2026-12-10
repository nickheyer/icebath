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

// TestCountSendsTheToolChoiceInTheToolConfig verifies that Count forwards toolConfig.toolChoice with tools and omits toolConfig when tool_choice="none".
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
			http.Error(w, "invalid JSON body", http.StatusBadRequest)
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
			t.Fatalf("Count(%s) = %d, err=%v", choice, tokens, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(counted) != 2 {
		t.Fatalf("expected 2 count requests, got %d", len(counted))
	}
	input, _ := counted[0]["input"].(map[string]any)
	converse, _ := input["converse"].(map[string]any)
	sameJSON(t, "counted toolConfig", converse["toolConfig"], `{"tools": [`+lookupSpec("lookup")+`], "toolChoice": {"any": {}}}`)
	sameJSON(t, "counted messages", converse["messages"], historyBlocks)
	sameJSON(t, "counted system", converse["system"], `[{"text": "Answer briefly."}]`)
	if _, leaked := converse["tool_choice"]; leaked {
		t.Errorf("count request leaked tool_choice: %v", converse["tool_choice"])
	}
	input, _ = counted[1]["input"].(map[string]any)
	converse, _ = input["converse"].(map[string]any)
	if _, config := converse["toolConfig"]; config {
		t.Errorf("tool_choice=none count unexpectedly sent toolConfig: %v", converse["toolConfig"])
	}
	sameJSON(t, "counted messages", converse["messages"], historyText)
}

// TestRefusedToolChoiceIsLeftToTheModel verifies that rejecting toolConfig.toolChoice teaches a lesson to drop it while retaining tools.
func TestRefusedToolChoiceIsLeftToTheModel(t *testing.T) {
	c := converseClient(t, "http://127.0.0.1:9", provider.Spec{Name: "kind-a"})
	request := &provider.Request{Model: "model-a", Messages: toolHistory(), Tools: lookup, Extra: map[string]any{"tool_choice": "required"}}
	sent := c.bodyOf(t, request, provider.Facts{})
	failure := &provider.APIError{StatusCode: http.StatusBadRequest, Kind: provider.ErrInvalidRequest,
		Message: "ValidationException: This model doesn't support the toolConfig.toolChoice.any field. Remove toolConfig.toolChoice.any and try again."}
	lessons := readConverse(failure, sent, provider.Facts{})
	if len(lessons) != 1 || lessons[0] != (transport.Lesson{Field: fieldToolChoice, Remedy: provider.RemedyDrop}) {
		t.Fatalf("unexpected lessons: %v", lessons)
	}
	facts := provider.Facts{}
	facts.Refuse(lessons[0].Field, lessons[0].Remedy)
	sameJSON(t, "toolConfig", c.bodyOf(t, request, facts)["toolConfig"], `{"tools": [`+lookupSpec("lookup")+`]}`)
	unchosen := c.bodyOf(t, &provider.Request{Model: "model-a", Messages: toolHistory(), Tools: lookup}, provider.Facts{})
	if slices.Contains(readConverse(failure, unchosen, provider.Facts{}), transport.Lesson{Field: fieldToolChoice, Remedy: provider.RemedyDrop}) {
		t.Error("unexpectedly learned to drop toolChoice when none was requested")
	}
}
