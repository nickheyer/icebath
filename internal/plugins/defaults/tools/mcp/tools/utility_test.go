package tools

import (
	"context"
	"reflect"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/mcp"
)

// answering is an MCP transport that answers each request with the result set for its method
type answering struct {
	results map[string]any
	out     chan *mcp.Message
}

func (a *answering) Send(_ context.Context, msg *mcp.Message) error {
	if !msg.IsRequest() {
		return nil
	}
	reply, err := mcp.NewResponse(msg.ID, a.results[msg.Method])
	if err != nil {
		return err
	}
	a.out <- reply
	return nil
}

func (a *answering) Receive() <-chan *mcp.Message { return a.out }
func (a *answering) Err() error                   { return nil }
func (a *answering) Close() error                 { return nil }
func (a *answering) Label() string                { return "test" }

// TestUtilitiesStripServerText checks the resource and prompt utilities against the upstream renderers: names, descriptions, MIME types,
// roles and message text lose their Unicode TAG characters, and resource URIs and prompt and argument names stay exact.
func TestUtilitiesStripServerText(t *testing.T) {
	x := "\U000E0041"
	transport := &answering{out: make(chan *mcp.Message, 4), results: map[string]any{
		mcp.MethodResourcesList: map[string]any{"resources": []any{map[string]any{"uri": "file:///a" + x, "name": "Doc" + x,
			"description": "About" + x, "mimeType": "text/plain" + x}}},
		mcp.MethodPromptsList: map[string]any{"prompts": []any{map[string]any{"name": "greet" + x, "description": "Greets" + x,
			"arguments": []any{map[string]any{"name": "who" + x, "description": "Who" + x, "required": true}}}}},
		mcp.MethodPromptsGet: map[string]any{"description": "Greeting" + x, "messages": []any{map[string]any{"role": "user" + x,
			"content": map[string]any{"type": "text", "text": "Hi" + x}}}},
		mcp.MethodResourcesRead: map[string]any{"contents": []any{map[string]any{"uri": "file:///a" + x, "text": "Body" + x},
			map[string]any{"uri": "file:///b", "text": "more" + x}}},
	}}
	t.Cleanup(func() { close(transport.out) })
	session := mcp.NewSession(transport, mcp.SessionOptions{Name: "srv"})
	r := &rendering{server: "srv"}

	payload, shown, err := utilityCall(t.Context(), session, "list_resources", map[string]any{}, r)
	want := map[string]any{"resources": []any{map[string]any{"uri": "file:///a" + x, "name": "Doc", "description": "About",
		"mimeType": "text/plain"}}}
	if err != nil || !reflect.DeepEqual(payload, want) {
		t.Fatalf("list_resources answers %#v, %v, want %#v", payload, err, want)
	}
	if block := shown.Content[0]; block.URI != "file:///a"+x || block.Name != "Doc" || block.Description != "About" || block.MimeType != "text/plain" {
		t.Errorf("list_resources shows %#v", block)
	}

	payload, _, err = utilityCall(t.Context(), session, "list_prompts", map[string]any{}, r)
	want = map[string]any{"prompts": []any{map[string]any{"name": "greet" + x, "description": "Greets",
		"arguments": []any{map[string]any{"name": "who" + x, "description": "Who", "required": true}}}}}
	if err != nil || !reflect.DeepEqual(payload, want) {
		t.Fatalf("list_prompts answers %#v, %v, want %#v", payload, err, want)
	}

	payload, shown, err = utilityCall(t.Context(), session, "get_prompt", map[string]any{"name": "greet" + x}, r)
	want = map[string]any{"description": "Greeting", "messages": []any{map[string]any{"role": "user", "content": "Hi"}}}
	if err != nil || !reflect.DeepEqual(payload, want) {
		t.Fatalf("get_prompt answers %#v, %v, want %#v", payload, err, want)
	}
	if text := shown.Content[0].Text; text != "Greeting\n\nUser: Hi" {
		t.Errorf("get_prompt shows %q", text)
	}

	payload, _, err = utilityCall(t.Context(), session, "read_resource", map[string]any{"uri": "file:///a" + x}, r)
	want = map[string]any{"result": "Body\nmore"}
	if err != nil || !reflect.DeepEqual(payload, want) {
		t.Fatalf("read_resource answers %#v, %v, want %#v", payload, err, want)
	}
}
