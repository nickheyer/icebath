package auxiliary

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// verdict is the test JSON schema requiring a verdict enum and an integer score (0-10).
var verdict = map[string]any{"type": "object", "required": []any{"verdict", "score"}, "additionalProperties": false,
	"properties": map[string]any{"verdict": map[string]any{"type": "string", "enum": []any{"bug", "feature"}},
		"score": map[string]any{"type": "integer", "minimum": 0, "maximum": 10}}}

func TestJSONAnswerCheckedAgainstTheSchema(t *testing.T) {
	stopped := &provider.Response{FinishReason: "stop"}
	for _, answer := range []string{`{"verdict": "bug", "score": 7}`, "```json\n{\"verdict\": \"bug\", \"score\": 7}\n```",
		`Here it is: {"verdict": "bug", "score": 7} as asked.`} {
		raw, why, err := judged(stopped, answer, 0, verdict)
		if err != nil || why != "" || raw != `{"verdict": "bug", "score": 7}` {
			t.Fatalf("judged(%q) = %q, %q, %v", answer, raw, why, err)
		}
	}
	for answer, want := range map[string]string{
		`{"verdict": "bug", "score": 11}`:             "it does not match the schema: score is 11, above the maximum of 10",
		`{"verdict": "question", "score": 1}`:         `it does not match the schema: verdict is "question", expected one of "bug", "feature"`,
		`{"verdict": "bug"}`:                          `it does not match the schema: it is missing "score"`,
		`{"verdict": "bug", "score": 1, "why": "x"}`:  `it does not match the schema: it has "why", which is not allowed`,
		`I think it is a bug.`:                        "no JSON value was found: I think it is a bug.",
		"   ":                                         "it is empty",
		`{"verdict": "bug", "score": "seven"} thanks`: "it does not match the schema: score is string, expected integer",
	} {
		_, why, err := judged(stopped, answer, 0, verdict)
		if err != nil || why != want {
			t.Fatalf("judged(%q) = %q, %v; want %q", answer, why, err, want)
		}
	}
	_, _, err := judged(&provider.Response{FinishReason: "content_filter"}, "I can't help with that.", 0, verdict)
	if err == nil || err.Error() != "The model refused to answer: I can't help with that." {
		t.Fatalf("expected refusal error, got %v", err)
	}
	_, _, err = judged(&provider.Response{FinishReason: "length"}, `{"verdict": "bug", "sco`, 64, verdict)
	if err == nil || !strings.Contains(err.Error(), "truncated at the 64-token limit before completing JSON") {
		t.Fatalf("expected truncation error, got %v", err)
	}
	if raw, _, err := judged(&provider.Response{FinishReason: "length"}, `{"verdict": "feature", "score": 2}`, 64, verdict); err != nil || raw == "" {
		t.Fatalf("complete answer at token limit failed: %v", err)
	}
	_, _, err = judged(&provider.Response{FinishReason: "stop", Cut: &provider.Cut{Stream: true}}, `{"verdict": "bug", "score": 3`, 0, verdict)
	if err == nil || !strings.Contains(err.Error(), "truncated before completing JSON") {
		t.Fatalf("expected stream-cut error, got %v", err)
	}
}

func TestSchemaAskedForInWords(t *testing.T) {
	format := &provider.Format{Name: "triage", Schema: verdict}
	given := []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_SYSTEM, Text: "Sort issues."}, {Role: sessionsv1.Role_ROLE_USER, Text: "It crashes."}}
	asked := instructed(given, format)
	if len(asked) != 2 || !strings.HasPrefix(asked[0].GetText(), "Sort issues.\n\nAnswer with one JSON value and nothing else") ||
		!strings.Contains(asked[0].GetText(), `JSON schema named triage:`) || !strings.Contains(asked[0].GetText(), `"maximum": 10`) {
		t.Fatalf("unexpected system message: %q", asked[0].GetText())
	}
	if given[0].GetText() != "Sort issues." {
		t.Fatal("instructed mutated input messages")
	}
	bare := instructed(given[1:], format)
	if len(bare) != 2 || bare[0].GetRole() != sessionsv1.Role_ROLE_SYSTEM || bare[1].GetText() != "It crashes." {
		t.Fatalf("unexpected messages when no system prompt provided: %v", bare)
	}
	if again := mending("no JSON value was found", format); !strings.HasPrefix(again, "That answer cannot be used: no JSON value was found. ") {
		t.Fatalf("unexpected repair prompt: %q", again)
	}
}

func TestPicturesBounded(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	media, err := Pictured([]Picture{{Data: png}, {Mime: "image/heic", Data: []byte{0, 0, 0, 24, 'f', 't', 'y', 'p'}}})
	if err != nil || len(media) != 2 || media[0].GetMimeType() != "image/png" || media[1].GetMimeType() != "image/heic" ||
		!bytes.Equal(media[0].GetData(), png) {
		t.Fatalf("Pictured failed: %v, %v", media, err)
	}
	many := make([]Picture, MostImages+1)
	for i := range many {
		many[i] = Picture{Data: png}
	}
	if _, err := Pictured(many); err == nil || !strings.Contains(err.Error(), "maximum is 16") {
		t.Fatalf("expected max-images error, got %v", err)
	}
	if _, err := Pictured([]Picture{{Data: png}, {Data: make([]byte, MostImageBytes)}}); err == nil ||
		!strings.Contains(err.Error(), "exceeds the 20 MB limit") {
		t.Fatalf("expected max-bytes error, got %v", err)
	}
	if _, err := Pictured([]Picture{{Mime: "image/png", Data: []byte("<html><body>hi</body></html>")}}); err == nil ||
		!strings.Contains(err.Error(), "contains text instead of image data") {
		t.Fatalf("expected text-payload error, got %v", err)
	}
	if _, err := Pictured([]Picture{{Mime: "application/pdf", Data: png}}); err == nil || !strings.Contains(err.Error(), "has MIME type application/pdf") {
		t.Fatalf("expected non-image MIME error, got %v", err)
	}
	if _, err := Pictured([]Picture{{}}); err == nil || err.Error() != "Image 1 is empty." {
		t.Fatalf("expected empty-image error, got %v", err)
	}
}

func TestCallsCountedForWhomTheyAreMade(t *testing.T) {
	a := &Auxiliary{spent: tallies{kept: map[tallyKey]*tally{}}}
	a.spent.kept[tallyKey{profile: "default", task: "extensions", of: "acme"}] = &tally{calls: 2, unpriced: 2, usage: provider.Usage{Output: 5}}
	a.spent.kept[tallyKey{profile: "default", task: "extensions"}] = &tally{calls: 1, unpriced: 1, usage: provider.Usage{Output: 1}}
	if _, err := a.Move("default", "work"); err != nil {
		t.Fatal(err)
	}
	summed := a.Tallied()["work"]
	if len(summed) != 1 || summed[0].Calls != 3 || summed[0].Usage.Output != 6 || summed[0].For != "" {
		t.Fatalf("unexpected Tallied result: %+v", summed)
	}
	if kept := a.spent.kept[tallyKey{profile: "work", task: "extensions", of: "acme"}]; kept == nil || kept.calls != 2 {
		t.Fatal("extension calls were not moved to target profile")
	}
}

// replied builds a test response with model, finish reason, text, and optional tool calls.
func replied(model, finish, text string, calls ...*sessionsv1.ToolCall) *provider.Response {
	return &provider.Response{FinishReason: finish, Model: model, Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text,
		ToolCalls: calls}}
}

// Verify tool calls returned during a JSON repair turn skip schema validation and preserve tools in the repair request.
func TestMendedToolCallsSkipTheSchema(t *testing.T) {
	cfg := settled(t, nil)
	calling := replied("vendor/model-c", "tool_calls", "", &sessionsv1.ToolCall{Id: "call-1", Name: "lookup", Arguments: `{"word": "bug"}`})
	client, wire := helperClient(cfg, &Registry{}, replied("vendor/model-b", "stop", "I think it is a bug."), calling)
	format := &provider.Format{Name: "triage", Schema: verdict}
	answer, err := client.Ask(t.Context(), Request{Task: "mcp", Messages: Prompt("", "Sort the issue."), Tools: lookup, Format: format})
	if err != nil {
		t.Fatalf("repair tool calls failed: %v", err)
	}
	if len(wire.asked) != 2 || len(wire.asked[1].Tools) != 1 {
		t.Fatalf("expected 2 requests with tools preserved, got %d requests", len(wire.asked))
	}
	mend := wire.asked[1].Messages
	if n := len(mend); n != 3 || mend[1].GetRole() != sessionsv1.Role_ROLE_ASSISTANT || mend[1].GetText() != "I think it is a bug." ||
		!strings.HasPrefix(mend[2].GetText(), "That answer cannot be used: no JSON value was found: I think it is a bug.") {
		t.Fatalf("unexpected repair messages: %v", mend)
	}
	if len(answer.Calls) != 1 || answer.Calls[0].GetId() != "call-1" || answer.Calls[0].GetArguments() != `{"word": "bug"}` {
		t.Errorf("unexpected answer calls: %v", answer.Calls)
	}
	if answer.Text != "" || answer.Finish != "tool_calls" || answer.Model != "vendor/model-c" || answer.Route.Model != "model-a" {
		t.Errorf("unexpected answer: text=%q finish=%q model=%q route.Model=%q", answer.Text, answer.Finish, answer.Model, answer.Route.Model)
	}
}

// Verify repaired answers use the repair turn's model ID, falling back to the initial turn's model ID when empty.
func TestMendedAnswerNamesItsModel(t *testing.T) {
	cfg := settled(t, nil)
	format := &provider.Format{Name: "triage", Schema: verdict}
	for _, c := range []struct{ mender, want string }{{"vendor/model-c", "vendor/model-c"}, {"", "vendor/model-b"}} {
		client, wire := helperClient(cfg, &Registry{}, replied("vendor/model-b", "stop", "It is a bug."),
			replied(c.mender, "stop", `{"verdict": "bug", "score": 7}`))
		answer, err := client.Ask(t.Context(), Request{Task: "mcp", Messages: Prompt("", "Sort the issue."), Format: format})
		if err != nil || len(wire.asked) != 2 {
			t.Fatalf("repair call failed: err=%v requests=%d", err, len(wire.asked))
		}
		if answer.Text != `{"verdict": "bug", "score": 7}` || answer.Finish != "stop" || answer.Model != c.want || len(answer.Calls) != 0 {
			t.Errorf("mender=%q: got text=%q finish=%q model=%q calls=%v, want model=%q", c.mender, answer.Text,
				answer.Finish, answer.Model, answer.Calls, c.want)
		}
	}
}

// Verify repair calls fail with noTools when the transport learns mid-call that the model lacks tool support.
func TestToolsDroppedDuringTheMendedCallAreRefused(t *testing.T) {
	providers := &provider.Registry{}
	var catalog *models.Models
	var tasks *Registry
	cfg := settled(t, func(cfg *config.Config) { tasks, catalog = hosted(cfg, providers) })
	client, wire := helperClient(cfg, tasks, replied("", "stop", "It is a bug."), replied("", "stop", `{"verdict": "bug", "score": 7}`))
	wire.during = func() {
		if len(wire.asked) == 2 {
			catalog.Learn(cfg, mainRoute, func(learned *provider.Facts) { learned.Tools = provider.No })
		}
	}
	format := &provider.Format{Name: "triage", Schema: verdict}
	_, err := client.Ask(t.Context(), Request{Task: "mcp", Messages: Prompt("", "Sort the issue."), Tools: lookup, Format: format})
	var refusal *noTools
	if !errors.As(err, &refusal) || len(wire.asked) != 2 {
		t.Fatalf("expected noTools after 2 requests, got err=%v requests=%d", err, len(wire.asked))
	}
}
