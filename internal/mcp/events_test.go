package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestEventCallShowsAnExcerpt checks that a result that is not an object reaches the error as an excerpt from the result: on one line,
// without the credential and the TAG characters, and cut to excerptLimit characters.
func TestEventCallShowsAnExcerpt(t *testing.T) {
	value, err := json.MarshalIndent([]string{hostile, strings.Repeat("line ", 100)}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	s := answering(t, func(string) json.RawMessage { return value })
	_, err = s.EventCall(context.Background(), MethodEventsSubscribe, map[string]any{"name": "build"})
	if err == nil {
		t.Fatal("a result that is not an object was taken")
	}
	got := err.Error()
	keepsSafe(t, "the refusal", got)
	shown, opened := strings.CutPrefix(got, "The MCP server answered events/subscribe with ")
	shown, closed := strings.CutSuffix(shown, ", which is not an object.")
	if !opened || !closed || !strings.HasPrefix(shown, `[ "refused [REDACTED]", "line line`) || strings.Contains(shown, "\n") ||
		utf8.RuneCountInString(shown) != excerptLimit {
		t.Errorf("the refusal reads %q", got)
	}

	granted := json.RawMessage(`{"refreshBefore":"2026-12-09T00:00:00Z","count":12345678901234567890}`)
	object := answering(t, func(string) json.RawMessage { return granted })
	result, err := object.EventCall(context.Background(), MethodEventsSubscribe, map[string]any{"name": "build"})
	if err != nil || result["refreshBefore"] != "2026-12-09T00:00:00Z" || result["count"] != json.Number("12345678901234567890") {
		t.Errorf("an object result comes back as %#v, %v", result, err)
	}
}
