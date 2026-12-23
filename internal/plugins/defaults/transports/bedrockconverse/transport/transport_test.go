package transport

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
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

func feedBedrockFrame(t *testing.T, s *stream, event string, payload map[string]any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.frame(&transport.Frame{Event: event, Data: string(raw)}); err != nil {
		t.Fatalf("frame(%q) failed: %v", event, err)
	}
}

func TestStreamTruncatedToolUse(t *testing.T) {
	c := converseClient(t, "http://127.0.0.1:9", provider.Spec{Name: "kind-a"})
	newPrepared := func(aliases map[string]string) *prepared {
		return &prepared{
			call:    &provider.Call{Route: c.route, Config: c.r.config},
			aliases: aliases,
		}
	}

	for _, stopReason := range []string{"max_tokens", "model_context_window_exceeded"} {
		for _, withStop := range []bool{true, false} {
			name := stopReason + "/open"
			if withStop {
				name = stopReason + "/stopped"
			}
			t.Run(name, func(t *testing.T) {
				p := newPrepared(nil)
				s := newStream(p, nil, nil)
				feedBedrockFrame(t, s, "contentBlockStart", map[string]any{
					"contentBlockIndex": float64(0),
					"start": map[string]any{
						"toolUse": map[string]any{"toolUseId": "call-1", "name": "tool-a"},
					},
				})
				feedBedrockFrame(t, s, "contentBlockDelta", map[string]any{
					"contentBlockIndex": float64(0),
					"delta": map[string]any{
						"toolUse": map[string]any{"input": `{"path":"a.txt","cont`},
					},
				})
				if withStop {
					feedBedrockFrame(t, s, "contentBlockStop", map[string]any{"contentBlockIndex": float64(0)})
				}
				feedBedrockFrame(t, s, "messageStop", map[string]any{"stopReason": stopReason})

				if err := s.finalizeTools(); err != nil {
					t.Fatalf("finalizeTools() error = %v", err)
				}
				if !slices.Equal(s.dropped, []string{"tool-a"}) {
					t.Fatalf("dropped = %v, want [tool-a]", s.dropped)
				}
				ordered := s.ordered()
				if len(ordered) != 1 {
					t.Fatalf("len(ordered) = %d, want 1", len(ordered))
				}
				block, _ := ordered[0].(map[string]any)
				tu, _ := block["toolUse"].(map[string]any)
				if _, ok := tu["input"].(map[string]any); !ok {
					t.Fatalf("toolUse.input = %T (%v), want map[string]any", tu["input"], tu["input"])
				}
				reply := s.parts.build(p, ordered, nil, s.reason)
				if reply.FinishReason != "length" {
					t.Fatalf("FinishReason = %q, want %q", reply.FinishReason, "length")
				}
				if len(reply.Message.ToolCalls) != 1 || reply.Message.ToolCalls[0].Name != "tool-a" {
					t.Fatalf("ToolCalls = %+v, want one call named tool-a", reply.Message.ToolCalls)
				}
			})
		}
	}

	t.Run("strict tool_use rejects unclosed tool block", func(t *testing.T) {
		s := newStream(newPrepared(nil), nil, nil)
		feedBedrockFrame(t, s, "contentBlockStart", map[string]any{
			"contentBlockIndex": float64(0),
			"start":             map[string]any{"toolUse": map[string]any{"toolUseId": "call-1", "name": "tool-a"}},
		})
		feedBedrockFrame(t, s, "contentBlockDelta", map[string]any{
			"contentBlockIndex": float64(0),
			"delta":             map[string]any{"toolUse": map[string]any{"input": `{"path":"a.txt","cont`}},
		})
		feedBedrockFrame(t, s, "messageStop", map[string]any{"stopReason": "tool_use"})

		err := s.finalizeTools()
		if _, ok := errors.AsType[*transport.StreamError](err); !ok {
			t.Fatalf("finalizeTools() error = %v, want *transport.StreamError", err)
		}
	})

	t.Run("strict tool_use rejects unrepairable input", func(t *testing.T) {
		s := newStream(newPrepared(nil), nil, nil)
		feedBedrockFrame(t, s, "contentBlockStart", map[string]any{
			"contentBlockIndex": float64(0),
			"start":             map[string]any{"toolUse": map[string]any{"toolUseId": "call-1", "name": "tool-a"}},
		})
		feedBedrockFrame(t, s, "contentBlockDelta", map[string]any{
			"contentBlockIndex": float64(0),
			"delta":             map[string]any{"toolUse": map[string]any{"input": `{"path": tru`}},
		})
		feedBedrockFrame(t, s, "contentBlockStop", map[string]any{"contentBlockIndex": float64(0)})
		feedBedrockFrame(t, s, "messageStop", map[string]any{"stopReason": "tool_use"})

		err := s.finalizeTools()
		if _, ok := errors.AsType[*transport.StreamError](err); !ok {
			t.Fatalf("finalizeTools() error = %v, want *transport.StreamError", err)
		}
	})

	t.Run("alias maps dropped tool name back", func(t *testing.T) {
		p := newPrepared(map[string]string{"tool-a": "tool-x"})
		s := newStream(p, nil, nil)
		feedBedrockFrame(t, s, "contentBlockStart", map[string]any{
			"contentBlockIndex": float64(0),
			"start":             map[string]any{"toolUse": map[string]any{"toolUseId": "call-1", "name": "tool-a"}},
		})
		feedBedrockFrame(t, s, "contentBlockDelta", map[string]any{
			"contentBlockIndex": float64(0),
			"delta":             map[string]any{"toolUse": map[string]any{"input": `{"path":"a.txt","cont`}},
		})
		feedBedrockFrame(t, s, "contentBlockStop", map[string]any{"contentBlockIndex": float64(0)})
		feedBedrockFrame(t, s, "messageStop", map[string]any{"stopReason": "max_tokens"})

		if err := s.finalizeTools(); err != nil {
			t.Fatalf("finalizeTools() error = %v", err)
		}
		if !slices.Equal(s.dropped, []string{"tool-x"}) {
			t.Fatalf("dropped = %v, want [tool-x]", s.dropped)
		}
		reply := s.parts.build(p, s.ordered(), nil, s.reason)
		if len(reply.Message.ToolCalls) != 1 || reply.Message.ToolCalls[0].Name != "tool-x" {
			t.Fatalf("ToolCalls = %+v, want one call named tool-x", reply.Message.ToolCalls)
		}
	})
}

func TestNormalizeContextWindowExceeded(t *testing.T) {
	c := converseClient(t, "http://127.0.0.1:9", provider.Spec{Name: "kind-a"})
	p := &prepared{call: &provider.Call{Route: c.route, Config: c.r.config}}
	answer := map[string]any{
		"output": map[string]any{
			"message": map[string]any{
				"content": []any{map[string]any{"text": "partial reply"}},
			},
		},
		"stopReason": "model_context_window_exceeded",
	}
	reply := c.normalize(p, answer)
	if reply.FinishReason != "length" || reply.Message.FinishReason != "length" {
		t.Fatalf("FinishReason = %q / %q, want length", reply.FinishReason, reply.Message.FinishReason)
	}
}
