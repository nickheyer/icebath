package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

func TestMessagesReadValidatesEffort(t *testing.T) {
	_, _, _, err := (messages{}).read([]byte(`{"model":"model-a","messages":[{"role":"user","content":"hi"}],"output_config":{"effort":"turbo"}}`))
	f, ok := errors.AsType[*failure](err)
	if !ok || f.Status != http.StatusBadRequest || !strings.Contains(f.Message, "Unsupported effort") {
		t.Fatalf("read(invalid effort) error = %v, want 400 Unsupported effort", err)
	}

	req, _, _, err := (messages{}).read([]byte(`{"model":"model-a","messages":[{"role":"user","content":"hi"}],"thinking":{"type":"adaptive"},"output_config":{"effort":"medium"}}`))
	if err != nil {
		t.Fatalf("read(valid effort) error = %v", err)
	}
	if req.Reasoning.Effort != "medium" {
		t.Fatalf("Reasoning.Effort = %q, want medium", req.Reasoning.Effort)
	}
}

func TestStreamForwardsRateLimitHeaders(t *testing.T) {
	dialects := []struct {
		name string
		d    dialect
	}{
		{"messages", messages{}},
		{"chat", &chat{}},
		{"responses", &responses{}},
	}
	for _, tc := range dialects {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			stream := tc.d.stream(rec, "vendor/model-a")
			defer stream.stop()
			headers := http.Header{
				"X-Ratelimit-Remaining-Requests": {"42"},
				"Retry-After":                    {"7"},
				"X-Internal-Secret":              {"drop-me"},
			}
			if err := stream.event(provider.StreamEvent{Kind: provider.EventOpened, Header: headers}); err != nil {
				t.Fatalf("EventOpened: %v", err)
			}
			if err := stream.event(provider.StreamEvent{Kind: provider.EventTextDelta, Text: "hello"}); err != nil {
				t.Fatalf("EventTextDelta: %v", err)
			}
			stream.end(&provider.Response{Message: &sessionsv1.Message{Text: "hello"}, FinishReason: "stop"})

			if got := rec.Header().Get("X-Ratelimit-Remaining-Requests"); got != "42" {
				t.Errorf("X-Ratelimit-Remaining-Requests = %q, want 42", got)
			}
			if got := rec.Header().Get("Retry-After"); got != "7" {
				t.Errorf("Retry-After = %q, want 7", got)
			}
			if got := rec.Header().Get("X-Internal-Secret"); got != "" {
				t.Errorf("X-Internal-Secret leaked: %q", got)
			}
		})
	}
}

// Verify that the Responses dialect hands custom tools upstream as functions taking one input string, keeps their grammars, and replays
// custom tool calls and their outputs with the reasoning summarized before them.
func TestResponsesReadsCustomTools(t *testing.T) {
	body := `{
		"model": "vendor/model-a",
		"tools": [
			{"type": "function", "name": "read", "parameters": {"type": "object", "properties": {"path": {"type": "string"}}}},
			{"type": "custom", "name": "apply_patch", "description": "Apply a patch", "format": {"type": "text"}},
			{"type": "custom", "name": "math", "format": {"type": "grammar", "syntax": "lark", "definition": "start: NUMBER"}},
			{"type": "custom", "name": "digits", "format": {"type": "grammar", "grammar": {"syntax": "regex", "definition": "^[0-9]+$"}}}
		],
		"input": [
			{"type": "message", "role": "user", "content": "patch it"},
			{"type": "reasoning", "summary": [{"type": "summary_text", "text": "Patching first."}]},
			{"type": "custom_tool_call", "call_id": "call_1", "name": "apply_patch", "input": "*** Begin Patch <a> & b"},
			{"type": "custom_tool_call_output", "call_id": "call_1", "output": [{"type": "input_text", "text": "ok"}]}
		]
	}`
	rs := &responses{}
	request, model, _, err := rs.read([]byte(body))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if model != "vendor/model-a" || len(request.Tools) != 4 || len(request.Messages) != 3 {
		t.Fatalf("read = (model %q, %d tools, %d messages), want (vendor/model-a, 4, 3)", model, len(request.Tools), len(request.Messages))
	}
	parameters := func(i int) map[string]any {
		function, _ := request.Tools[i]["function"].(map[string]any)
		object, _ := function["parameters"].(map[string]any)
		return object
	}
	input := func(i int) map[string]any {
		properties, _ := parameters(i)["properties"].(map[string]any)
		field, _ := properties[customParam].(map[string]any)
		return field
	}
	required, _ := parameters(1)["required"].([]string)
	if request.Tools[1]["type"] != "function" || parameters(1)["additionalProperties"] != false || input(1)["type"] != "string" ||
		len(required) != 1 || required[0] != customParam {
		t.Errorf("custom tool upstream = %+v, want a function taking one required input string", request.Tools[1])
	}
	if description, _ := input(2)["description"].(string); !strings.Contains(description, "start: NUMBER") {
		t.Errorf("lark custom tool input = %+v, want the grammar in its description", input(2))
	}
	if input(3)["pattern"] != "^[0-9]+$" {
		t.Errorf("regex custom tool input = %+v, want the grammar as its pattern", input(3))
	}
	if !rs.custom["apply_patch"] || !rs.custom["math"] || !rs.custom["digits"] || rs.custom["read"] {
		t.Errorf("custom tools = %v, want apply_patch, math and digits only", rs.custom)
	}
	assistant := request.Messages[1]
	if assistant.GetReasoning() != "Patching first." || len(assistant.GetToolCalls()) != 1 {
		t.Fatalf("assistant turn = %+v, want the reasoning and one call", assistant)
	}
	arguments := assistant.GetToolCalls()[0].GetArguments()
	var wrapper map[string]string
	if err := json.Unmarshal([]byte(arguments), &wrapper); err != nil || len(wrapper) != 1 || wrapper[customParam] != "*** Begin Patch <a> & b" {
		t.Errorf("custom tool call arguments = %s, want the input under %q", arguments, customParam)
	}
	if !strings.Contains(arguments, "*** Begin Patch <a> & b") {
		t.Errorf("custom tool call arguments = %s, want the input written as given, without HTML escapes", arguments)
	}
	if output := request.Messages[2]; output.GetToolCallId() != "call_1" || output.GetToolName() != "apply_patch" || output.GetText() != "ok" {
		t.Errorf("custom tool output = %+v, want call_1 from apply_patch saying ok", output)
	}
}

// Verify that the Responses dialect refuses tools it cannot relay faithfully: a nameless tool, two tools under one name, an unknown custom
// format or grammar syntax, a grammar without a definition, and a custom tool call whose input is not a string.
func TestResponsesRefusesMalformedCustomTools(t *testing.T) {
	for name, body := range map[string]string{
		"a nameless custom tool":             `{"tools":[{"type":"custom"}],"input":"hi"}`,
		"a function and a custom tool alike": `{"tools":[{"type":"function","name":"edit"},{"type":"custom","name":"edit"}],"input":"hi"}`,
		"two custom tools alike":             `{"tools":[{"type":"custom","name":"edit"},{"type":"custom","name":"edit"}],"input":"hi"}`,
		"an unknown format":                  `{"tools":[{"type":"custom","name":"edit","format":{"type":"json"}}],"input":"hi"}`,
		"an unknown grammar syntax":          `{"tools":[{"type":"custom","name":"edit","format":{"type":"grammar","syntax":"peg","definition":"x"}}],"input":"hi"}`,
		"a grammar without a definition":     `{"tools":[{"type":"custom","name":"edit","format":{"type":"grammar","syntax":"lark"}}],"input":"hi"}`,
		"a custom call with object input":    `{"input":[{"type":"custom_tool_call","call_id":"call_1","name":"edit","input":{"patch":"x"}}]}`,
	} {
		_, _, _, err := (&responses{}).read([]byte(body))
		if f, ok := errors.AsType[*failure](err); !ok || f.Status != http.StatusBadRequest {
			t.Errorf("read with %s = %v, want a 400 failure", name, err)
		}
	}
}

// Verify that a dialect value read for a second request forgets the custom tools of the first, so a function of the same name answers as
// a function call.
func TestResponsesReadForgetsEarlierCustomTools(t *testing.T) {
	rs := &responses{}
	if _, _, _, err := rs.read([]byte(`{"tools":[{"type":"custom","name":"edit"}],"input":"hi"}`)); err != nil {
		t.Fatalf("first read: %v", err)
	}
	if _, _, _, err := rs.read([]byte(`{"tools":[{"type":"function","name":"edit"}],"input":"hi"}`)); err != nil {
		t.Fatalf("second read: %v", err)
	}
	reply := &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT,
		ToolCalls: []*sessionsv1.ToolCall{{Id: "call_1", Name: "edit", Arguments: `{"input":"x"}`}}}, FinishReason: "tool_calls"}
	out := outputs(reply, rs.custom)
	if len(out) != 1 {
		t.Fatalf("outputs after a second read = %+v, want one item", out)
	}
	if first, _ := out[0].(map[string]any); first["type"] != "function_call" {
		t.Errorf("outputs after a second read = %+v, want a function_call", out)
	}
}

// Verify that the freeform input of a custom tool call is recovered from whatever arguments the model gave the function standing in for it.
func TestCustomInputRecoversTheFreeformText(t *testing.T) {
	for arguments, want := range map[string]string{
		`{"input":"*** Begin Patch"}`:     "*** Begin Patch",
		`{"input":"diff","note":"extra"}`: "diff",
		`{"patch":"diff"}`:                "diff",
		`{"input":{"lines":["a"]}}`:       `{"lines":["a"]}`,
		`{"input":42}`:                    "42",
		`{"input":null}`:                  "",
		`{}`:                              "",
		``:                                "",
		`  `:                              "",
		`null`:                            "",
		`*** Begin Patch`:                 "*** Begin Patch",
		`{"input":"unterminated`:          `{"input":"unterminated`,
		`{"a":"x","b":"y"}`:               `{"a":"x","b":"y"}`,
		`["a"]`:                           `["a"]`,
	} {
		if got := customInput(arguments); got != want {
			t.Errorf("customInput(%q) = %q, want %q", arguments, got, want)
		}
	}
	if got := customInput(wrapped("a < b && c")); got != "a < b && c" {
		t.Errorf("customInput(wrapped) = %q, want the input back", got)
	}
}

// Verify that a reply returns calls to custom tools as custom_tool_call items with their freeform input and calls to functions as
// function_call items, both in a complete answer and in a stream that follows the Responses streaming events for each kind.
func TestResponsesAnswersCustomToolCalls(t *testing.T) {
	rs := &responses{}
	if _, _, _, err := rs.read([]byte(`{"tools":[{"type":"custom","name":"apply_patch"},{"type":"function","name":"read"}],"input":"hi"}`)); err != nil {
		t.Fatalf("read: %v", err)
	}
	reply := &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{
		{Id: "call_1", Name: "apply_patch", Arguments: `{"input":"a < b"}`},
		{Id: "call_2", Name: "read", Arguments: `{"path":"a.go"}`},
	}}, FinishReason: "tool_calls"}

	rec := httptest.NewRecorder()
	rs.answer(rec, "vendor/model-a", reply)
	var answered struct {
		Output []map[string]any `json:"output"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &answered); err != nil {
		t.Fatalf("answer body: %v", err)
	}
	if len(answered.Output) != 2 {
		t.Fatalf("answer output = %+v, want two items", answered.Output)
	}
	if custom := answered.Output[0]; custom["type"] != "custom_tool_call" || custom["call_id"] != "call_1" || custom["name"] != "apply_patch" ||
		custom["input"] != "a < b" || custom["status"] != "completed" {
		t.Errorf("answered custom call = %+v", custom)
	}
	if function := answered.Output[1]; function["type"] != "function_call" || function["call_id"] != "call_2" ||
		function["arguments"] != `{"path":"a.go"}` {
		t.Errorf("answered function call = %+v", function)
	}

	rec = httptest.NewRecorder()
	streamed := rs.stream(rec, "vendor/model-a")
	streamed.end(reply)
	streamed.stop()
	var kinds []string
	var events []map[string]any
	for frame := range strings.SplitSeq(strings.TrimSpace(rec.Body.String()), "\n\n") {
		for line := range strings.SplitSeq(frame, "\n") {
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			var event map[string]any
			if err := json.Unmarshal([]byte(data), &event); err != nil {
				t.Fatalf("stream event %s: %v", data, err)
			}
			kind, _ := event["type"].(string)
			kinds, events = append(kinds, kind), append(events, event)
		}
	}
	want := []string{"response.created", "response.in_progress",
		"response.output_item.added", "response.custom_tool_call_input.delta", "response.custom_tool_call_input.done", "response.output_item.done",
		"response.output_item.added", "response.function_call_arguments.delta", "response.function_call_arguments.done", "response.output_item.done",
		"response.completed"}
	if !slices.Equal(kinds, want) {
		t.Fatalf("stream events = %v, want %v", kinds, want)
	}
	added, _ := events[2]["item"].(map[string]any)
	if added["type"] != "custom_tool_call" || added["status"] != "in_progress" || added["input"] != "" || added["call_id"] != "call_1" ||
		added["name"] != "apply_patch" || events[2]["output_index"] != float64(0) {
		t.Errorf("custom call added = %+v", events[2])
	}
	if delta := events[3]; delta["delta"] != "a < b" || delta["item_id"] != added["id"] || delta["output_index"] != float64(0) {
		t.Errorf("custom call input delta = %+v", delta)
	}
	if done := events[4]; done["input"] != "a < b" || done["item_id"] != added["id"] || done["output_index"] != float64(0) {
		t.Errorf("custom call input done = %+v", done)
	}
	if item, _ := events[5]["item"].(map[string]any); item["type"] != "custom_tool_call" || item["status"] != "completed" ||
		item["input"] != "a < b" || item["id"] != added["id"] || item["call_id"] != "call_1" {
		t.Errorf("custom call done = %+v", events[5])
	}
	completed, _ := events[10]["response"].(map[string]any)
	output, _ := completed["output"].([]any)
	if len(output) != 2 {
		t.Fatalf("completed response output = %+v, want two items", output)
	}
	if first, _ := output[0].(map[string]any); first["type"] != "custom_tool_call" || first["input"] != "a < b" {
		t.Errorf("completed response output = %+v", output)
	}
}

// Verify that the Chat Completions dialect relays custom tools the same way: as functions taking one input string upstream, with custom
// tool calls replayed from history, a name shared with a function refused, and calls answered and streamed as custom tool calls carrying
// their freeform input.
func TestChatRelaysCustomTools(t *testing.T) {
	body := `{
		"model": "vendor/model-a",
		"tools": [
			{"type": "function", "function": {"name": "read", "parameters": {"type": "object", "properties": {}}}},
			{"type": "custom", "custom": {"name": "apply_patch", "description": "Apply a patch",
				"format": {"type": "grammar", "grammar": {"syntax": "lark", "definition": "start: LINE"}}}}
		],
		"messages": [
			{"role": "user", "content": "patch it"},
			{"role": "assistant", "tool_calls": [{"id": "call_1", "type": "custom", "custom": {"name": "apply_patch", "input": "*** Begin Patch"}}]},
			{"role": "tool", "tool_call_id": "call_1", "content": "ok"}
		]
	}`
	c := &chat{}
	request, _, _, err := c.read([]byte(body))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(request.Tools) != 2 || len(request.Messages) != 3 || !c.custom["apply_patch"] || c.custom["read"] {
		t.Fatalf("read = (%d tools, %d messages, custom %v), want (2, 3, apply_patch only)", len(request.Tools), len(request.Messages), c.custom)
	}
	function, _ := request.Tools[1]["function"].(map[string]any)
	parameters, _ := function["parameters"].(map[string]any)
	properties, _ := parameters["properties"].(map[string]any)
	input, _ := properties[customParam].(map[string]any)
	if description, _ := input["description"].(string); request.Tools[1]["type"] != "function" || function["name"] != "apply_patch" ||
		!strings.Contains(description, "start: LINE") {
		t.Errorf("custom tool upstream = %+v, want a function whose input describes the grammar", request.Tools[1])
	}
	calls := request.Messages[1].GetToolCalls()
	if len(calls) != 1 || calls[0].GetId() != "call_1" || calls[0].GetName() != "apply_patch" || calls[0].GetArguments() != `{"input":"*** Begin Patch"}` {
		t.Errorf("replayed custom tool call = %+v", calls)
	}
	if output := request.Messages[2]; output.GetToolName() != "apply_patch" || output.GetText() != "ok" {
		t.Errorf("custom tool output = %+v", output)
	}
	if _, _, _, err := (&chat{}).read([]byte(`{"messages":[{"role":"user","content":"hi"}],"tools":[` +
		`{"type":"function","function":{"name":"edit"}},{"type":"custom","custom":{"name":"edit"}}]}`)); err == nil {
		t.Errorf("read with a function and a custom tool sharing a name succeeded, want a 400 failure")
	}

	reply := &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{
		{Id: "call_2", Name: "apply_patch", Arguments: `{"input":"diff"}`},
		{Id: "call_3", Name: "read", Arguments: `{}`},
	}}, FinishReason: "tool_calls"}
	rec := httptest.NewRecorder()
	c.answer(rec, "vendor/model-a", reply)
	var answered struct {
		Choices []struct {
			Message struct {
				ToolCalls []map[string]any `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &answered); err != nil {
		t.Fatalf("answer body: %v", err)
	}
	if len(answered.Choices) != 1 || len(answered.Choices[0].Message.ToolCalls) != 2 {
		t.Fatalf("answer = %s, want one choice with two tool calls", rec.Body.String())
	}
	custom, plain := answered.Choices[0].Message.ToolCalls[0], answered.Choices[0].Message.ToolCalls[1]
	if written, _ := custom["custom"].(map[string]any); custom["type"] != "custom" || custom["id"] != "call_2" || written["name"] != "apply_patch" ||
		written["input"] != "diff" {
		t.Errorf("answered custom tool call = %+v", custom)
	}
	if plain["type"] != "function" || plain["id"] != "call_3" {
		t.Errorf("answered function call = %+v", plain)
	}

	rec = httptest.NewRecorder()
	out := c.stream(rec, "vendor/model-a")
	out.end(reply)
	out.stop()
	if streamed := rec.Body.String(); !strings.Contains(streamed, `"custom":{"input":"diff","name":"apply_patch"}`) ||
		!strings.Contains(streamed, `"type":"custom"`) || !strings.Contains(streamed, `"function":{"arguments":"{}","name":"read"}`) {
		t.Errorf("streamed tool calls = %s, want a custom tool call and a function call", streamed)
	}
}
