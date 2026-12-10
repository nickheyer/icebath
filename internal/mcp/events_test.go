package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestEventCallShowsAnExcerpt verifies that non-object results produce a single-line, redacted excerpt capped at excerptLimit characters.
func TestEventCallShowsAnExcerpt(t *testing.T) {
	value, err := json.MarshalIndent([]string{hostile, strings.Repeat("line ", 100)}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	s := answering(t, func(string) json.RawMessage { return value })
	_, err = s.EventCall(context.Background(), MethodEventsSubscribe, map[string]any{"name": "build"})
	if err == nil {
		t.Fatal("expected error for non-object result")
	}
	got := err.Error()
	keepsSafe(t, "error message", got)
	shown, opened := strings.CutPrefix(got, "MCP server returned a non-object response for events/subscribe: ")
	shown, closed := strings.CutSuffix(shown, ".")
	if !opened || !closed || !strings.HasPrefix(shown, `[ "refused [REDACTED]", "line line`) || strings.Contains(shown, "\n") ||
		utf8.RuneCountInString(shown) != excerptLimit {
		t.Errorf("unexpected error message: %q", got)
	}

	granted := json.RawMessage(`{"refreshBefore":"2026-12-09T00:00:00Z","count":12345678901234567890}`)
	object := answering(t, func(string) json.RawMessage { return granted })
	result, err := object.EventCall(context.Background(), MethodEventsSubscribe, map[string]any{"name": "build"})
	if err != nil || result["refreshBefore"] != "2026-12-09T00:00:00Z" || result["count"] != json.Number("12345678901234567890") {
		t.Errorf("EventCall object result = %#v, err = %v", result, err)
	}
}
