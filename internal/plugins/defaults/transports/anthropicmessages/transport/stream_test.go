package transport

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

func testAnthropicStream(t *testing.T, aliases map[string]string, subscription bool, known map[string]bool) *stream {
	t.Helper()
	c := messagesClient(t, provider.Spec{Name: "kind-a"})
	p := &prepared{
		call:         &provider.Call{Route: c.route, Config: c.r.config},
		refused:      transport.Refused{Route: c.route, Model: c.route.Model, Kinds: c.r.providers},
		aliases:      aliases,
		subscription: subscription,
		known:        known,
	}
	return &stream{
		c:       c,
		p:       p,
		acc:     newAccumulator(),
		writing: map[int]bool{},
		status:  http.StatusOK,
	}
}

func feedAnthropicEvent(t *testing.T, s *stream, name string, payload map[string]any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.event(name, payload, string(raw)); err != nil {
		t.Fatalf("event(%q) failed: %v", name, err)
	}
}

func startAnthropicMessage(t *testing.T, s *stream) {
	t.Helper()
	feedAnthropicEvent(t, s, "message_start", map[string]any{
		"message": map[string]any{
			"id":    "msg-1",
			"type":  "message",
			"role":  "assistant",
			"model": "model-a",
		},
	})
}

func TestStreamKeepsTruncatedToolUseOnMaxTokens(t *testing.T) {
	cases := []struct {
		name     string
		partial  string
		wantArgs string
	}{
		{name: "unclosed string", partial: `{"path":"a.txt","content":"hel`},
		{name: "unclosed object", partial: `{"path":"a.txt"`, wantArgs: `{"path":"a.txt"}`},
		{name: "unrepairable partial JSON", partial: `{"path": tru`, wantArgs: `{}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := testAnthropicStream(t, map[string]string{}, false, nil)
			startAnthropicMessage(t, s)
			feedAnthropicEvent(t, s, "content_block_start", map[string]any{
				"index": float64(0),
				"content_block": map[string]any{
					"type": "tool_use",
					"id":   "call-1",
					"name": "tool-a",
				},
			})
			feedAnthropicEvent(t, s, "content_block_delta", map[string]any{
				"index": float64(0),
				"delta": map[string]any{
					"type":         "input_json_delta",
					"partial_json": tc.partial,
				},
			})
			feedAnthropicEvent(t, s, "content_block_stop", map[string]any{"index": float64(0)})
			feedAnthropicEvent(t, s, "message_delta", map[string]any{
				"delta": map[string]any{"stop_reason": "max_tokens"},
			})
			feedAnthropicEvent(t, s, "message_stop", map[string]any{})

			resp, err := s.finish()
			if err != nil {
				t.Fatalf("finish() error = %v", err)
			}
			if resp.FinishReason != "length" {
				t.Fatalf("FinishReason = %q, want %q", resp.FinishReason, "length")
			}
			if len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].Name != "tool-a" {
				t.Fatalf("ToolCalls = %+v, want one call named tool-a", resp.Message.ToolCalls)
			}
			if tc.wantArgs != "" && resp.Message.ToolCalls[0].Arguments != tc.wantArgs {
				t.Fatalf("Arguments = %q, want %q", resp.Message.ToolCalls[0].Arguments, tc.wantArgs)
			}
			if resp.Cut == nil || resp.Cut.Stream || !slices.Equal(resp.Cut.Dropped, []string{"tool-a"}) {
				t.Fatalf("Cut = %+v, want non-nil Stream=false Dropped=[tool-a]", resp.Cut)
			}
		})
	}
}

func TestStreamKeepsTextBeforeTruncatedToolUse(t *testing.T) {
	s := testAnthropicStream(t, map[string]string{}, false, nil)
	startAnthropicMessage(t, s)
	feedAnthropicEvent(t, s, "content_block_start", map[string]any{
		"index":         float64(0),
		"content_block": map[string]any{"type": "text", "text": ""},
	})
	feedAnthropicEvent(t, s, "content_block_delta", map[string]any{
		"index": float64(0),
		"delta": map[string]any{"type": "text_delta", "text": "Checking files."},
	})
	feedAnthropicEvent(t, s, "content_block_stop", map[string]any{"index": float64(0)})
	feedAnthropicEvent(t, s, "content_block_start", map[string]any{
		"index": float64(1),
		"content_block": map[string]any{
			"type": "tool_use",
			"id":   "call-1",
			"name": "tool-a",
		},
	})
	feedAnthropicEvent(t, s, "content_block_delta", map[string]any{
		"index": float64(1),
		"delta": map[string]any{
			"type":         "input_json_delta",
			"partial_json": `{"path":"a.txt","content":"hel`,
		},
	})
	feedAnthropicEvent(t, s, "content_block_stop", map[string]any{"index": float64(1)})
	feedAnthropicEvent(t, s, "message_delta", map[string]any{
		"delta": map[string]any{"stop_reason": "max_tokens"},
	})
	feedAnthropicEvent(t, s, "message_stop", map[string]any{})

	resp, err := s.finish()
	if err != nil {
		t.Fatalf("finish() error = %v", err)
	}
	if resp.Message.Text != "Checking files." {
		t.Fatalf("Message.Text = %q, want %q", resp.Message.Text, "Checking files.")
	}
	if len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].Name != "tool-a" {
		t.Fatalf("ToolCalls = %+v, want one call named tool-a", resp.Message.ToolCalls)
	}
	if resp.Cut == nil || !slices.Equal(resp.Cut.Dropped, []string{"tool-a"}) {
		t.Fatalf("Cut = %+v, want Dropped=[tool-a]", resp.Cut)
	}
}

func TestStreamDropsOnlyLastCutToolUse(t *testing.T) {
	s := testAnthropicStream(t, map[string]string{}, false, nil)
	startAnthropicMessage(t, s)
	feedAnthropicEvent(t, s, "content_block_start", map[string]any{
		"index":         float64(0),
		"content_block": map[string]any{"type": "tool_use", "id": "call-1", "name": "tool-a"},
	})
	feedAnthropicEvent(t, s, "content_block_delta", map[string]any{
		"index": float64(0),
		"delta": map[string]any{"type": "input_json_delta", "partial_json": `{"path":"a.txt"}`},
	})
	feedAnthropicEvent(t, s, "content_block_stop", map[string]any{"index": float64(0)})
	feedAnthropicEvent(t, s, "content_block_start", map[string]any{
		"index":         float64(1),
		"content_block": map[string]any{"type": "tool_use", "id": "call-2", "name": "tool-b"},
	})
	feedAnthropicEvent(t, s, "content_block_delta", map[string]any{
		"index": float64(1),
		"delta": map[string]any{"type": "input_json_delta", "partial_json": `{"path":"b.txt","content":"hel`},
	})
	feedAnthropicEvent(t, s, "content_block_stop", map[string]any{"index": float64(1)})
	feedAnthropicEvent(t, s, "message_delta", map[string]any{
		"delta": map[string]any{"stop_reason": "max_tokens"},
	})
	feedAnthropicEvent(t, s, "message_stop", map[string]any{})

	resp, err := s.finish()
	if err != nil {
		t.Fatalf("finish() error = %v", err)
	}
	if len(resp.Message.ToolCalls) != 2 {
		t.Fatalf("len(ToolCalls) = %d, want 2", len(resp.Message.ToolCalls))
	}
	if resp.Cut == nil || !slices.Equal(resp.Cut.Dropped, []string{"tool-b"}) {
		t.Fatalf("Cut = %+v, want Dropped=[tool-b]", resp.Cut)
	}
}

func TestStreamOmitsCutServerToolUseOnMaxTokens(t *testing.T) {
	s := testAnthropicStream(t, map[string]string{}, false, nil)
	startAnthropicMessage(t, s)
	feedAnthropicEvent(t, s, "content_block_start", map[string]any{
		"index":         float64(0),
		"content_block": map[string]any{"type": "server_tool_use", "id": "call-1", "name": "tool-a"},
	})
	feedAnthropicEvent(t, s, "content_block_delta", map[string]any{
		"index": float64(0),
		"delta": map[string]any{"type": "input_json_delta", "partial_json": `{"query":"hel`},
	})
	feedAnthropicEvent(t, s, "content_block_stop", map[string]any{"index": float64(0)})
	feedAnthropicEvent(t, s, "message_delta", map[string]any{
		"delta": map[string]any{"stop_reason": "max_tokens"},
	})
	feedAnthropicEvent(t, s, "message_stop", map[string]any{})

	resp, err := s.finish()
	if err != nil {
		t.Fatalf("finish() error = %v", err)
	}
	if resp.FinishReason != "length" {
		t.Fatalf("FinishReason = %q, want %q", resp.FinishReason, "length")
	}
	if len(resp.Message.ToolCalls) != 0 {
		t.Fatalf("ToolCalls = %+v, want none", resp.Message.ToolCalls)
	}
	if resp.Cut != nil {
		t.Fatalf("Cut = %+v, want nil", resp.Cut)
	}
}

func TestStreamRejectsMalformedToolUseOnToolUseStop(t *testing.T) {
	s := testAnthropicStream(t, map[string]string{}, false, nil)
	startAnthropicMessage(t, s)
	feedAnthropicEvent(t, s, "content_block_start", map[string]any{
		"index":         float64(0),
		"content_block": map[string]any{"type": "tool_use", "id": "call-1", "name": "tool-a"},
	})
	feedAnthropicEvent(t, s, "content_block_delta", map[string]any{
		"index": float64(0),
		"delta": map[string]any{"type": "input_json_delta", "partial_json": `{"path":"a.txt","content":"hel`},
	})
	feedAnthropicEvent(t, s, "content_block_stop", map[string]any{"index": float64(0)})
	feedAnthropicEvent(t, s, "message_delta", map[string]any{
		"delta": map[string]any{"stop_reason": "tool_use"},
	})
	feedAnthropicEvent(t, s, "message_stop", map[string]any{})

	resp, err := s.finish()
	if resp != nil {
		t.Fatalf("finish() response = %+v, want nil", resp)
	}
	apiErr, ok := errors.AsType[*provider.APIError](err)
	if !ok || apiErr.Reason != provider.ReasonEmpty {
		t.Fatalf("finish() error = %v, want empty-reply APIError", err)
	}
}

func TestNormalizeEmptyContentByStopReason(t *testing.T) {
	s := testAnthropicStream(t, map[string]string{}, false, nil)

	resp, err := s.c.normalize(s.p, map[string]any{"content": []any{}, "stop_reason": "max_tokens"}, nil, http.StatusOK)
	if err != nil {
		t.Fatalf("normalize(max_tokens) error = %v", err)
	}
	if resp.FinishReason != "length" {
		t.Fatalf("FinishReason = %q, want %q", resp.FinishReason, "length")
	}

	if _, err := s.c.normalize(s.p, map[string]any{"content": []any{}, "stop_reason": "tool_use"}, nil, http.StatusOK); err == nil {
		t.Fatal("normalize(tool_use, empty content) succeeded, want empty-reply error")
	} else if apiErr, ok := errors.AsType[*provider.APIError](err); !ok || apiErr.Reason != provider.ReasonEmpty {
		t.Fatalf("normalize(tool_use, empty content) error = %v, want ReasonEmpty", err)
	}

	if _, err := s.c.normalize(s.p, map[string]any{"stop_reason": "max_tokens"}, nil, http.StatusOK); err == nil {
		t.Fatal("normalize(missing content) succeeded, want error")
	}
}

func TestStreamDroppedMapsWireNamesBack(t *testing.T) {
	cases := []struct {
		name         string
		wireName     string
		aliases      map[string]string
		subscription bool
		known        map[string]bool
		wantName     string
	}{
		{
			name:     "alias map",
			wireName: "wire-a",
			aliases:  map[string]string{"wire-a": "tool-a"},
			wantName: "tool-a",
		},
		{
			name:         "subscription wire name",
			wireName:     mcpPrefix + "tool-a",
			aliases:      map[string]string{},
			subscription: true,
			known:        map[string]bool{"tool-a": true},
			wantName:     "tool-a",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := testAnthropicStream(t, tc.aliases, tc.subscription, tc.known)
			startAnthropicMessage(t, s)
			feedAnthropicEvent(t, s, "content_block_start", map[string]any{
				"index":         float64(0),
				"content_block": map[string]any{"type": "tool_use", "id": "call-1", "name": tc.wireName},
			})
			feedAnthropicEvent(t, s, "content_block_delta", map[string]any{
				"index": float64(0),
				"delta": map[string]any{"type": "input_json_delta", "partial_json": `{"path":"a.txt","content":"hel`},
			})
			feedAnthropicEvent(t, s, "content_block_stop", map[string]any{"index": float64(0)})
			feedAnthropicEvent(t, s, "message_delta", map[string]any{
				"delta": map[string]any{"stop_reason": "max_tokens"},
			})
			feedAnthropicEvent(t, s, "message_stop", map[string]any{})

			resp, err := s.finish()
			if err != nil {
				t.Fatalf("finish() error = %v", err)
			}
			if resp.Cut == nil || !slices.Equal(resp.Cut.Dropped, []string{tc.wantName}) {
				t.Fatalf("Cut = %+v, want Dropped=[%s]", resp.Cut, tc.wantName)
			}
			if len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].Name != tc.wantName {
				t.Fatalf("ToolCalls = %+v, want name %q", resp.Message.ToolCalls, tc.wantName)
			}
		})
	}
}
