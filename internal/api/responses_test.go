package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	apiconfig "github.com/lotekrelay/icebath/v2/internal/api/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// outputs formats Responses API output items into compact "<type> ..." lines for test assertions.
func outputs(t *testing.T, answer map[string]any) []string {
	t.Helper()
	var out []string
	items, _ := answer["output"].([]any)
	for _, one := range items {
		item := one.(map[string]any)
		line := item["type"].(string)
		switch item["type"] {
		case "message":
			line += " " + item["content"].([]any)[0].(map[string]any)["text"].(string)
		case "function_call":
			line += " " + item["name"].(string) + " " + item["call_id"].(string) + " " + item["arguments"].(string)
		case "function_call_output":
			line += " " + item["call_id"].(string) + " " + item["output"].([]any)[0].(map[string]any)["text"].(string)
		case "reasoning":
			line += " " + item["summary"].([]any)[0].(map[string]any)["text"].(string)
		}
		if item["status"] != "completed" || item["id"] == "" {
			t.Errorf("incomplete or missing ID on output item: %v", item)
		}
		out = append(out, line)
	}
	return out
}

func TestResponses(t *testing.T) {
	a, cfg, agent, at := answering(t)
	agent.does["Check the disk"] = []runner.Step{
		{Reasoning: "Let me "}, {Reasoning: "look."},
		{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "terminal", Arguments: `{"command":"df"}`}}}},
		{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "call-1", ToolName: "terminal", Text: "42% used of a very large disk"}},
		{Delta: "The disk is "}, {Delta: "42% full."},
	}
	agent.ends["Check the disk"] = runner.Reply{Text: "The disk is 42% full."}
	if err := cfg.Set(apiconfig.ToolOutputLimit, 8); err != nil {
		t.Fatal(err)
	}
	ask := func(body map[string]any) (int, http.Header, map[string]any) {
		t.Helper()
		return call(t, http.MethodPost, at+"/v1/responses", body, nil)
	}
	// Verify synchronous response includes reasoning, tool calls, truncated output, reply, and usage.
	status, headers, got := ask(map[string]any{"model": "helper", "instructions": "Be brief.", "input": "Check the disk"})
	id, _ := got["id"].(string)
	if status != http.StatusOK || got["object"] != "response" || got["status"] != "completed" || got["model"] != "helper" || !strings.HasPrefix(id, "resp_") ||
		headers.Get("X-Icebath-Session-Id") == "" {
		t.Fatalf("unexpected response %d %v", status, got)
	}
	want := []string{"reasoning Let me look.", `function_call terminal call-1 {"command":"df"}`,
		"function_call_output call-1 42% used\n[21 characters omitted]", "message The disk is 42% full."}
	if held := outputs(t, got); strings.Join(held, " | ") != strings.Join(want, " | ") {
		t.Errorf("response outputs = %q", held)
	}
	if used := got["usage"].(map[string]any); used["input_tokens"] != float64(11) || used["output_tokens"] != float64(7) || used["total_tokens"] != float64(18) {
		t.Errorf("response usage = %v", used)
	}
	if drove := agent.runs(); len(drove) != 1 || drove[0].Instructions != "Be brief." || drove[0].Text != "Check the disk" || !drove[0].Unattended {
		t.Fatalf("unexpected agent request %+v", drove)
	}
	session := agent.runs()[0].Session
	// Verify stored response retrieval, continuation via previous_response_id, and deletion.
	status, _, kept := call(t, http.MethodGet, at+"/v1/responses/"+id, nil, nil)
	if status != http.StatusOK || kept["id"] != id || len(kept["output"].([]any)) != 4 {
		t.Errorf("GET response returned %d %v", status, kept)
	}
	_, _, next := ask(map[string]any{"input": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": "And the memory?"}}}},
		"previous_response_id": id})
	if drove := agent.runs(); len(drove) != 2 || drove[1].Session != session || drove[1].Text != "And the memory?" {
		t.Errorf("continuation request = %+v", drove[len(drove)-1])
	}
	if held := outputs(t, next); len(held) != 1 || held[0] != "message You said: And the memory?" {
		t.Errorf("continuation outputs = %q", held)
	}
	status, _, gone := call(t, http.MethodDelete, at+"/v1/responses/"+id, nil, nil)
	if status != http.StatusOK || gone["deleted"] != true || gone["id"] != id {
		t.Errorf("DELETE response returned %d %v", status, gone)
	}
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		if status, _, told := call(t, method, at+"/v1/responses/"+id, nil, nil); status != http.StatusNotFound ||
			told["error"].(map[string]any)["message"] != "Response "+id+" was not found." {
			t.Errorf("%s deleted response returned %d %v", method, status, told)
		}
	}
	if status, _, _ := ask(map[string]any{"input": "More", "previous_response_id": id}); status != http.StatusNotFound {
		t.Errorf("continuing from deleted response returned %d", status)
	}
	// Named conversations share a session, and store=false prevents persisting the response.
	ask(map[string]any{"input": "One", "conversation": "trip"})
	_, _, unkept := ask(map[string]any{"input": "Two", "conversation": map[string]any{"id": "trip"}, "store": false})
	drove := agent.runs()
	if drove[len(drove)-1].Session != drove[len(drove)-2].Session || drove[len(drove)-1].Session == session {
		t.Errorf("named conversation ran in %q after %q", drove[len(drove)-1].Session, drove[len(drove)-2].Session)
	}
	if status, _, _ := call(t, http.MethodGet, at+"/v1/responses/"+unkept["id"].(string), nil, nil); status != http.StatusNotFound {
		t.Errorf("store=false response was persisted: %d", status)
	}
	// Explicit conversation_history seeds a new session that the named conversation subsequently follows.
	before := len(agent.runs())
	_, _, told := ask(map[string]any{"input": []any{map[string]any{"role": "user", "content": "Not this"}, map[string]any{"role": "user", "content": "Three"}},
		"conversation": "trip", "instructions": "Be brief.", "conversation_history": []any{map[string]any{"role": "user", "content": "Where to?"},
			map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "To Rome."}}}}})
	drove = agent.runs()
	fresh := drove[len(drove)-1]
	if len(drove) != before+1 || fresh.Text != "Three" || fresh.Instructions != "Be brief." || fresh.Session == drove[before-1].Session || told["status"] != "completed" {
		t.Fatalf("explicit history request = %+v, response = %v", fresh, told)
	}
	store, err := a.runner.Store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	transcript, _ := store.Messages(context.Background(), fresh.Session, sessions.Model)
	var lines []string
	for _, message := range transcript {
		lines = append(lines, message.GetText())
	}
	if strings.Join(lines, " | ") != "Where to? | To Rome. | Three | You said: Three" {
		t.Errorf("seeded session transcript = %q", lines)
	}
	ask(map[string]any{"input": "Four", "conversation": "trip"})
	if drove = agent.runs(); drove[len(drove)-1].Session != fresh.Session {
		t.Errorf("follow-up ran in %q instead of %q", drove[len(drove)-1].Session, fresh.Session)
	}
	for what, history := range map[string]any{"non-array history": "earlier", "missing role": []any{map[string]any{"content": "x"}},
		"missing content": []any{map[string]any{"role": "user"}}} {
		if status, _, got := ask(map[string]any{"input": "Hi", "conversation_history": history}); status != http.StatusBadRequest ||
			!strings.Contains(got["error"].(map[string]any)["message"].(string), "conversation_history") {
			t.Errorf("%s returned %d %v", what, status, got)
		}
	}
	// Stored response bodies are written outside state.json and pruned beyond StoredResponses.
	folder := filepath.Join(cfg.ProfileDir("default"), "api")
	index, _ := os.ReadFile(filepath.Join(folder, "state.json"))
	if strings.Contains(string(index), "You said") || !strings.Contains(string(index), `"responses"`) {
		t.Errorf("state.json should not inline response bodies: %s", index)
	}
	files, _ := os.ReadDir(filepath.Join(folder, "responses"))
	kept2 := a.kept(cfg).Responses
	if len(files) == 0 || len(files) != len(kept2) {
		t.Errorf("response body file count (%d) != state index count (%d)", len(files), len(kept2))
	}
	if err := cfg.Set(apiconfig.StoredResponses, 1); err != nil {
		t.Fatal(err)
	}
	_, _, only := ask(map[string]any{"input": "Five"})
	if files, _ = os.ReadDir(filepath.Join(folder, "responses")); len(files) != 1 {
		t.Errorf("expected 1 stored response file after pruning, got %d", len(files))
	}
	if status, _, again := call(t, http.MethodGet, at+"/v1/responses/"+only["id"].(string), nil, nil); status != http.StatusOK || again["id"] != only["id"] {
		t.Errorf("GET retained response returned %d %v", status, again)
	}
	// Empty failures produce status=failed with error details.
	agent.ends["Break"] = runner.Reply{Failure: "The model is down."}
	_, _, failed := ask(map[string]any{"input": "Break"})
	if failed["status"] != "failed" || failed["error"].(map[string]any)["message"] != "The model is down." ||
		strings.Join(outputs(t, failed), "") != "message The model is down." {
		t.Errorf("failed response = %v", failed)
	}
	// Invalid inputs return 400 Bad Request.
	for what, body := range map[string]map[string]any{"missing input": {"model": "helper"}, "null input": {"input": nil},
		"conflicting continuation": {"input": "Hi", "conversation": "trip", "previous_response_id": "resp_x"}, "numeric input": {"input": 7}} {
		if status, _, got := ask(body); status != http.StatusBadRequest {
			t.Errorf("%s returned %d %v", what, status, got)
		}
	}
	// Streaming Responses API emits sequentially numbered lifecycle and delta events.
	_, events := streamed(t, at+"/v1/responses", map[string]any{"input": "Check the disk", "stream": true, "conversation": "disk"})
	var kinds []string
	text := ""
	var last map[string]any
	for i, event := range events {
		var data map[string]any
		if err := json.Unmarshal([]byte(event[1]), &data); err != nil {
			t.Fatalf("invalid event JSON %q: %v", event[1], err)
		}
		if data["type"] != event[0] || data["sequence_number"] != float64(i) {
			t.Errorf("event %d = %q seq=%v type=%v", i, event[0], data["sequence_number"], data["type"])
		}
		kinds = append(kinds, strings.TrimPrefix(event[0], "response."))
		if event[0] == "response.output_text.delta" {
			text += data["delta"].(string)
		}
		last = data
	}
	order := "created output_item.added reasoning_summary_part.added reasoning_summary_text.delta reasoning_summary_text.delta " +
		"reasoning_summary_text.done reasoning_summary_part.done output_item.done output_item.added output_item.done output_item.added " +
		"output_item.done output_item.added output_text.delta output_text.delta output_text.done output_item.done completed"
	if strings.Join(kinds, " ") != order || text != "The disk is 42% full." {
		t.Errorf("stream events = %q text=%q", kinds, text)
	}
	whole, _ := last["response"].(map[string]any)
	if whole["status"] != "completed" || strings.Join(outputs(t, whole), " | ") != strings.Join(want, " | ") {
		t.Errorf("final response payload = %v", whole)
	}
	if drove = agent.runs(); drove[len(drove)-1].Unattended {
		t.Error("streaming request should allow interactive approvals")
	}
}

func TestRefusedResponseMakesNoSession(t *testing.T) {
	a, cfg, agent, at := answering(t)
	if err := cfg.Set(apiconfig.MaxRuns, 1); err != nil {
		t.Fatal(err)
	}
	release, done := holdRun(t, agent, at+"/v1/responses", map[string]any{"input": "Hold"}, 1)

	history := []any{
		map[string]any{"role": "user", "content": "Prior question"},
		map[string]any{"role": "assistant", "content": "Prior answer"},
	}
	before := sessionCount(t, a, cfg)

	status, _, got := call(t, http.MethodPost, at+"/v1/responses", map[string]any{
		"input":                "Refused",
		"conversation_history": history,
	}, nil)
	if status != http.StatusTooManyRequests || got["error"].(map[string]any)["code"] != "rate_limit_exceeded" {
		t.Fatalf("refused response = %d %v, want 429 rate_limit_exceeded", status, got)
	}
	if after := sessionCount(t, a, cfg); after != before {
		t.Fatalf("refused response created a session: before=%d after=%d", before, after)
	}

	status, _, got = call(t, http.MethodPost, at+"/v1/responses", map[string]any{
		"input":                "Refused named",
		"conversation":         "name-a",
		"conversation_history": history,
	}, nil)
	if status != http.StatusTooManyRequests || got["error"].(map[string]any)["code"] != "rate_limit_exceeded" {
		t.Fatalf("refused named response = %d %v, want 429 rate_limit_exceeded", status, got)
	}
	if after := sessionCount(t, a, cfg); after != before {
		t.Fatalf("refused named response created a session: before=%d after=%d", before, after)
	}

	raw, _ := json.Marshal(map[string]any{
		"input":                "Refused stream",
		"stream":               true,
		"conversation_history": history,
	})
	resp, err := http.Post(at+"/v1/responses", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("refused streaming response status = %d, want 429", resp.StatusCode)
	}
	if after := sessionCount(t, a, cfg); after != before {
		t.Fatalf("refused streaming response created a session: before=%d after=%d", before, after)
	}

	release()
	if held := <-done; held.err != nil || held.status != http.StatusOK {
		t.Fatalf("held response = status %d err %v, want 200", held.status, held.err)
	}
}
