package api

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	apiconfig "github.com/nickheyer/icebath/v2/internal/api/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The things an answer of the responses API holds, each as a line of its kind and what it says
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
			t.Errorf("a thing of the answer is told as %v", item)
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
	// The answer holds what the agent did on the way and what it wrote, with what it used
	status, headers, got := ask(map[string]any{"model": "helper", "instructions": "Be brief.", "input": "Check the disk"})
	id, _ := got["id"].(string)
	if status != http.StatusOK || got["object"] != "response" || got["status"] != "completed" || got["model"] != "helper" || !strings.HasPrefix(id, "resp_") ||
		headers.Get("X-Icebath-Session-Id") == "" {
		t.Fatalf("the answer is %d %v", status, got)
	}
	want := []string{"reasoning Let me look.", `function_call terminal call-1 {"command":"df"}`,
		"function_call_output call-1 42% used\n[21 more characters were left out]", "message The disk is 42% full."}
	if held := outputs(t, got); strings.Join(held, " | ") != strings.Join(want, " | ") {
		t.Errorf("the answer holds %q", held)
	}
	if used := got["usage"].(map[string]any); used["input_tokens"] != float64(11) || used["output_tokens"] != float64(7) || used["total_tokens"] != float64(18) {
		t.Errorf("the answer used %v", used)
	}
	if drove := agent.runs(); len(drove) != 1 || drove[0].Instructions != "Be brief." || drove[0].Text != "Check the disk" || !drove[0].Unattended {
		t.Fatalf("the agent was asked %+v", drove)
	}
	session := agent.runs()[0].Session
	// The answer is kept: it is told again when asked for, a later request goes on from it, and it goes when it is deleted
	status, _, kept := call(t, http.MethodGet, at+"/v1/responses/"+id, nil, nil)
	if status != http.StatusOK || kept["id"] != id || len(kept["output"].([]any)) != 4 {
		t.Errorf("the kept answer is %d %v", status, kept)
	}
	_, _, next := ask(map[string]any{"input": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": "And the memory?"}}}},
		"previous_response_id": id})
	if drove := agent.runs(); len(drove) != 2 || drove[1].Session != session || drove[1].Text != "And the memory?" {
		t.Errorf("a request that goes on from an answer was run as %+v", drove[len(drove)-1])
	}
	if held := outputs(t, next); len(held) != 1 || held[0] != "message You said: And the memory?" {
		t.Errorf("the next answer holds %q", held)
	}
	status, _, gone := call(t, http.MethodDelete, at+"/v1/responses/"+id, nil, nil)
	if status != http.StatusOK || gone["deleted"] != true || gone["id"] != id {
		t.Errorf("deleting the answer gave %d %v", status, gone)
	}
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		if status, _, told := call(t, method, at+"/v1/responses/"+id, nil, nil); status != http.StatusNotFound ||
			told["error"].(map[string]any)["message"] != "There is no response "+id+"." {
			t.Errorf("%s of a deleted answer gave %d %v", method, status, told)
		}
	}
	if status, _, _ := ask(map[string]any{"input": "More", "previous_response_id": id}); status != http.StatusNotFound {
		t.Errorf("going on from a deleted answer gave %d", status)
	}
	// A conversation a program names goes on in one session, and an answer the request has not kept is not kept
	ask(map[string]any{"input": "One", "conversation": "trip"})
	_, _, unkept := ask(map[string]any{"input": "Two", "conversation": map[string]any{"id": "trip"}, "store": false})
	drove := agent.runs()
	if drove[len(drove)-1].Session != drove[len(drove)-2].Session || drove[len(drove)-1].Session == session {
		t.Errorf("a named conversation went on in %q after %q", drove[len(drove)-1].Session, drove[len(drove)-2].Session)
	}
	if status, _, _ := call(t, http.MethodGet, at+"/v1/responses/"+unkept["id"].(string), nil, nil); status != http.StatusNotFound {
		t.Errorf("an answer the request had not kept was kept: %d", status)
	}
	// What was said before can be told with the request, which then counts in place of anything else that tells it: the answer is
	// written in a session that starts with it, and a conversation the request names goes on from there
	before := len(agent.runs())
	_, _, told := ask(map[string]any{"input": []any{map[string]any{"role": "user", "content": "Not this"}, map[string]any{"role": "user", "content": "Three"}},
		"conversation": "trip", "instructions": "Be brief.", "conversation_history": []any{map[string]any{"role": "user", "content": "Where to?"},
			map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "To Rome."}}}}})
	drove = agent.runs()
	fresh := drove[len(drove)-1]
	if len(drove) != before+1 || fresh.Text != "Three" || fresh.Instructions != "Be brief." || fresh.Session == drove[before-1].Session || told["status"] != "completed" {
		t.Fatalf("a request that tells what was said before was run as %+v, answered %v", fresh, told)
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
		t.Errorf("the session of the told history holds %q", lines)
	}
	ask(map[string]any{"input": "Four", "conversation": "trip"})
	if drove = agent.runs(); drove[len(drove)-1].Session != fresh.Session {
		t.Errorf("the conversation went on in %q, not in the session of the told history %q", drove[len(drove)-1].Session, fresh.Session)
	}
	for what, history := range map[string]any{"a history that is no list": "earlier", "a message with no role": []any{map[string]any{"content": "x"}},
		"a message that says nothing": []any{map[string]any{"role": "user"}}} {
		if status, _, got := ask(map[string]any{"input": "Hi", "conversation_history": history}); status != http.StatusBadRequest ||
			!strings.Contains(got["error"].(map[string]any)["message"].(string), "conversation_history") {
			t.Errorf("%s gave %d %v", what, status, got)
		}
	}
	// What a kept answer said is a file of its own beside what the profile keeps of the API, and goes with the answer
	folder := filepath.Join(cfg.ProfileDir("default"), "api")
	index, _ := os.ReadFile(filepath.Join(folder, "state.json"))
	if strings.Contains(string(index), "You said") || !strings.Contains(string(index), `"responses"`) {
		t.Errorf("what the profile keeps of the API holds what the answers said: %s", index)
	}
	files, _ := os.ReadDir(filepath.Join(folder, "responses"))
	kept2 := a.kept(cfg).Responses
	if len(files) == 0 || len(files) != len(kept2) {
		t.Errorf("%d files hold what %d kept answers said", len(files), len(kept2))
	}
	if err := cfg.Set(apiconfig.StoredResponses, 1); err != nil {
		t.Fatal(err)
	}
	_, _, only := ask(map[string]any{"input": "Five"})
	if files, _ = os.ReadDir(filepath.Join(folder, "responses")); len(files) != 1 {
		t.Errorf("%d files are kept for the one answer the profile keeps", len(files))
	}
	if status, _, again := call(t, http.MethodGet, at+"/v1/responses/"+only["id"].(string), nil, nil); status != http.StatusOK || again["id"] != only["id"] {
		t.Errorf("the one kept answer is %d %v", status, again)
	}
	// A reply that failed with nothing written is a failed answer
	agent.ends["Break"] = runner.Reply{Failure: "The model is down."}
	_, _, failed := ask(map[string]any{"input": "Break"})
	if failed["status"] != "failed" || failed["error"].(map[string]any)["message"] != "The model is down." ||
		strings.Join(outputs(t, failed), "") != "message The model is down." {
		t.Errorf("a failed reply is told as %v", failed)
	}
	// What asks nothing is refused
	for what, body := range map[string]map[string]any{"no input": {"model": "helper"}, "an input that is nothing": {"input": nil},
		"two places to go on from": {"input": "Hi", "conversation": "trip", "previous_response_id": "resp_x"}, "an input of no kind": {"input": 7}} {
		if status, _, got := ask(body); status != http.StatusBadRequest {
			t.Errorf("%s gave %d %v", what, status, got)
		}
	}
	// The same answer comes as events while it is made, numbered in order, each thing opened and closed
	_, events := streamed(t, at+"/v1/responses", map[string]any{"input": "Check the disk", "stream": true, "conversation": "disk"})
	var kinds []string
	text := ""
	var last map[string]any
	for i, event := range events {
		var data map[string]any
		if err := json.Unmarshal([]byte(event[1]), &data); err != nil {
			t.Fatalf("an event holds %q: %v", event[1], err)
		}
		if data["type"] != event[0] || data["sequence_number"] != float64(i) {
			t.Errorf("event %d is %q numbered %v as %v", i, event[0], data["sequence_number"], data["type"])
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
		t.Errorf("the stream wrote %q as %q", text, kinds)
	}
	whole, _ := last["response"].(map[string]any)
	if whole["status"] != "completed" || strings.Join(outputs(t, whole), " | ") != strings.Join(want, " | ") {
		t.Errorf("the stream ended with %v", whole)
	}
	if drove = agent.runs(); drove[len(drove)-1].Unattended {
		t.Error("a stream that carries its prompts was run as one nobody answers")
	}
}
