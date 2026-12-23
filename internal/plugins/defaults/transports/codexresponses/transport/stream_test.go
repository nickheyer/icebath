package transport

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

func feedEvents(t *testing.T, events ...map[string]any) map[string]any {
	t.Helper()
	a := newAssembler("model-a")
	for _, ev := range events {
		if _, err := a.feed(ev); err != nil {
			t.Fatalf("feed(%v): %v", ev["type"], err)
		}
	}
	return a.result()
}

func TestIncompleteReplyWithDoneFunctionCallReportsLength(t *testing.T) {
	t.Parallel()
	assembled := feedEvents(t,
		map[string]any{
			"type":         "response.output_item.added",
			"output_index": float64(0),
			"item":         map[string]any{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "read_file", "status": "in_progress"},
		},
		map[string]any{
			"type":         "response.function_call_arguments.delta",
			"item_id":      "fc_1",
			"output_index": float64(0),
			"delta":        `{"path":"a.go"}`,
		},
		map[string]any{
			"type":         "response.output_item.done",
			"output_index": float64(0),
			"item": map[string]any{
				"type": "function_call", "id": "fc_1", "call_id": "call_1",
				"name": "read_file", "arguments": `{"path":"a.go"}`, "status": "completed",
			},
		},
		map[string]any{
			"type": "response.incomplete",
			"response": map[string]any{
				"id":                 "resp_1",
				"status":             "incomplete",
				"incomplete_details": map[string]any{"reason": "max_output_tokens"},
			},
		},
	)
	p := &prepared{model: "model-a"}
	out, err := normalize(p, assembled, "openai", "model-a", true)
	if err != nil {
		t.Fatal(err)
	}
	if !out.exhausted || out.finish != "length" {
		t.Fatalf("normalize = (finish=%q, exhausted=%v), want (length, true)", out.finish, out.exhausted)
	}
}

func TestInProgressCustomToolCallIsNotExecuted(t *testing.T) {
	t.Parallel()
	assembled := feedEvents(t,
		map[string]any{
			"type":         "response.output_item.added",
			"output_index": float64(0),
			"item":         map[string]any{"type": "custom_tool_call", "id": "ctc_1", "call_id": "call_c1", "name": "apply_patch", "status": "in_progress"},
		},
		map[string]any{
			"type":         "response.custom_tool_call_input.delta",
			"item_id":      "ctc_1",
			"output_index": float64(0),
			"delta":        "*** Begin Patch\n",
		},
		map[string]any{
			"type":         "response.output_item.done",
			"output_index": float64(0),
			"item": map[string]any{
				"type": "custom_tool_call", "id": "ctc_1", "call_id": "call_c1",
				"name": "apply_patch", "input": "*** Begin Patch\n", "status": "in_progress",
			},
		},
		map[string]any{
			"type":     "response.completed",
			"response": map[string]any{"id": "resp_2", "status": "completed"},
		},
	)
	p := &prepared{model: "model-a", customParams: map[string]string{"apply_patch": "patch"}}
	out, err := normalize(p, assembled, "openai", "model-a", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.calls) != 0 {
		t.Fatalf("in_progress custom_tool_call produced %d calls, want 0", len(out.calls))
	}
	if out.finish == "tool_calls" {
		t.Fatalf("finish = %q, must not be tool_calls for an in_progress custom call", out.finish)
	}
}

func TestCustomFreeformToolRoundTripsEndToEnd(t *testing.T) {
	t.Parallel()
	defs := []map[string]any{
		{
			"type": "function",
			"function": map[string]any{
				"name":        "apply_patch",
				"description": "Applies a patch.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"patch": map[string]any{"type": "string", "description": "Unified patch text."},
					},
					"required": []string{"patch"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]any{
				"name":        "read_file",
				"description": "Reads a file.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path":   map[string]any{"type": "string"},
						"offset": map[string]any{"type": "integer"},
					},
					"required": []string{"path"},
				},
			},
		},
	}

	c := &client{}
	p := &prepared{request: &provider.Request{}, model: "model-a", knowledge: &transport.Model{}}
	declared, _, err := c.tools(p, defs)
	if err != nil {
		t.Fatal(err)
	}
	if len(declared) != 2 {
		t.Fatalf("declared %d tools, want 2", len(declared))
	}
	customDecl := declared[0]
	if customDecl["type"] != "custom" || customDecl["name"] != "apply_patch" {
		t.Fatalf("first tool = %#v, want type=custom name=apply_patch", customDecl)
	}
	format, _ := customDecl["format"].(map[string]any)
	if format["type"] != "text" {
		t.Fatalf("custom format = %#v, want type=text", format)
	}
	if declared[1]["type"] != "function" || declared[1]["name"] != "read_file" {
		t.Fatalf("second tool = %#v, want type=function name=read_file", declared[1])
	}

	patchText := "*** Begin Patch\n+hello\n*** End Patch"
	assembled := feedEvents(t,
		map[string]any{
			"type":         "response.output_item.added",
			"output_index": float64(0),
			"item":         map[string]any{"type": "custom_tool_call", "id": "ctc_1", "call_id": "call_patch", "name": "apply_patch", "status": "in_progress"},
		},
		map[string]any{
			"type":         "response.custom_tool_call_input.delta",
			"item_id":      "ctc_1",
			"output_index": float64(0),
			"delta":        "*** Begin Patch\n",
		},
		map[string]any{
			"type":         "response.custom_tool_call_input.done",
			"item_id":      "ctc_1",
			"output_index": float64(0),
			"input":        patchText,
		},
		map[string]any{
			"type":         "response.output_item.done",
			"output_index": float64(0),
			"item": map[string]any{
				"type": "custom_tool_call", "id": "ctc_1", "call_id": "call_patch",
				"name": "apply_patch", "input": patchText, "status": "completed",
			},
		},
		map[string]any{
			"type":     "response.completed",
			"response": map[string]any{"id": "resp_3", "status": "completed"},
		},
	)

	out, err := normalize(p, assembled, "openai", "model-a", true)
	if err != nil {
		t.Fatal(err)
	}
	if out.finish != "tool_calls" || len(out.calls) != 1 {
		t.Fatalf("normalize = (finish=%q, calls=%d), want (tool_calls, 1)", out.finish, len(out.calls))
	}
	var gotArgs map[string]any
	if err := json.Unmarshal([]byte(out.calls[0].GetArguments()), &gotArgs); err != nil {
		t.Fatalf("unmarshal wrapped arguments %q: %v", out.calls[0].GetArguments(), err)
	}
	if !reflect.DeepEqual(gotArgs, map[string]any{"patch": patchText}) {
		t.Fatalf("wrapped arguments = %#v, want patch=%q", gotArgs, patchText)
	}

	assistantMsg := out.message()
	toolMsg := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "call_patch", Text: "applied"}
	items, _, err := input(context.Background(), []*sessionsv1.Message{assistantMsg, toolMsg}, replayRules{sanitize: func(s string) string { return s }})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("replayed %d items, want 2: %#v", len(items), items)
	}
	callItem, _ := items[0].(map[string]any)
	outItem, _ := items[1].(map[string]any)
	if callItem["type"] != "custom_tool_call" || callItem["call_id"] != "call_patch" || callItem["name"] != "apply_patch" || callItem["input"] != patchText {
		t.Fatalf("replayed custom call = %#v", callItem)
	}
	if outItem["type"] != "custom_tool_call_output" || outItem["call_id"] != "call_patch" || outItem["output"] != "applied" {
		t.Fatalf("replayed custom output = %#v", outItem)
	}

	// Verify refusal learning falls back to regular function declarations.
	lessons := customTools(&provider.APIError{StatusCode: 400, Message: "Unsupported tool type: custom"}, map[string]any{"tools": declared}, p.knowledge.Facts)
	if len(lessons) != 1 || lessons[0].Field != fieldCustomTools || lessons[0].Remedy != provider.RemedyDrop {
		t.Fatalf("customTools lessons = %+v, want drop %s", lessons, fieldCustomTools)
	}
	p.knowledge.Facts.Refuse(lessons[0].Field, lessons[0].Remedy)
	fallback, _, err := c.tools(p, defs)
	if err != nil {
		t.Fatal(err)
	}
	if fallback[0]["type"] != "function" {
		t.Fatalf("after refusal, first tool type = %v, want function", fallback[0]["type"])
	}
}
