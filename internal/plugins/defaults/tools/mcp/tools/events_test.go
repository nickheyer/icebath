package tools

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/events"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// TestEventTypesKeepNamesExact checks list_event_types against the upstream resource list renderer: every string of an event type loses
// its Unicode TAG characters, map keys included, the event name stays exact because subscribe_event sends it back, and the input schema
// keeps each argument name and each value the server matches exact while its free text loses the hidden characters, as the input
// schema of a server tool does. Numbers keep the digits the server wrote.
func TestEventTypesKeepNamesExact(t *testing.T) {
	m, cfg, _ := managed(t, "")
	x := "\U000E0041"
	transport := &answering{out: make(chan *mcp.Message, 4), results: map[string]any{
		mcp.MethodEventsList: map[string]any{"events": []any{
			map[string]any{"name": "issue.opened" + x, "description": "Opened" + hiddenOrder, "title" + x: "Issue", "ttlMs": 86400000,
				"inputSchema": map[string]any{"type": "object", "description": "Where" + x, "required": []any{"repo" + x},
					"properties": map[string]any{"repo" + x: map[string]any{"type": "string", "description": "Repository" + x,
						"enum": []any{"a" + x, "b"}}}}},
			"plain" + x,
		}},
	}}
	t.Cleanup(func() { close(transport.out) })
	session := mcp.NewSession(transport, mcp.SessionOptions{Name: "srv"})
	got, err := m.pool(cfg).listEventTypes(t.Context(), session, "srv")
	want := map[string]any{"events": []any{
		map[string]any{"name": "issue.opened" + x, "description": "Opened", "title": "Issue", "ttlMs": json.Number("86400000"),
			"inputSchema": map[string]any{"type": "object", "description": "Where", "required": []any{"repo" + x},
				"properties": map[string]any{"repo" + x: map[string]any{"type": "string", "description": "Repository",
					"enum": []any{"a" + x, "b"}}}}},
		"plain",
	}, "subscriptions": []any{}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("list_event_types answers %#v, %v, want %#v", got, err, want)
	}
}

// TestEventTypeWithoutAnObject checks event types that are not objects: each loses its TAG characters and keeps its shape.
func TestEventTypeWithoutAnObject(t *testing.T) {
	x := "\U000E0041"
	for _, c := range []struct{ in, want any }{
		{"named" + x, "named"},
		{[]any{"a" + x, json.Number("1")}, []any{"a", json.Number("1")}},
		{json.Number("2"), json.Number("2")},
		{nil, nil},
		{map[string]any{"description": "no name" + x}, map[string]any{"description": "no name"}},
	} {
		if got := eventType(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("the event type %#v reads %#v, want %#v", c.in, got, c.want)
		}
	}
}

// TestRefusalKeepsServerTextSafe checks the error object of a refusal that the model reads against upstream _mcp_error: the code as the
// server sent it, the message and every string in the data, map keys included, without the credential and the TAG characters, and the
// numbers of the data in the digits the server wrote.
func TestRefusalKeepsServerTextSafe(t *testing.T) {
	x := "\U000E0041"
	data := `{"reason":"bad token=secretvalue` + hiddenOrder + `","limit":12345678901234567890,"items":["x` + x + `",true,null],` +
		`"note` + x + `":"n"}`
	got := rpcRefusal(&mcp.RPCError{Code: events.CodeForbidden, Message: "denied token=secretvalue" + hiddenOrder, Data: json.RawMessage(data)})
	want := map[string]any{"code": events.CodeForbidden, "message": "denied [REDACTED]", "data": map[string]any{"reason": "bad [REDACTED]",
		"limit": json.Number("12345678901234567890"), "items": []any{"x", true, nil}, "note": "n"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the refusal reads %#v, want %#v", got, want)
	}
	for _, empty := range []json.RawMessage{nil, json.RawMessage("null")} {
		if got := rpcRefusal(&mcp.RPCError{Code: -32603, Message: "failed", Data: empty}); !reflect.DeepEqual(got,
			map[string]any{"code": -32603, "message": "failed"}) {
			t.Errorf("a refusal with the data %q reads %#v", empty, got)
		}
	}
}

// TestSubscribeKeepsServerTextSafe checks subscribe_event against upstream _subscribe_event: a refusal puts the route back as it was and
// answers with the safe error object, which the user reads too, and a grant answers with the server's refreshBefore without TAG
// characters.
func TestSubscribeKeepsServerTextSafe(t *testing.T) {
	m, cfg, _ := managed(t, "")
	r := routing(t, m, cfg)
	p := m.pool(cfg)
	args := map[string]any{"name": "issue.opened", "arguments": map[string]any{"repo": "icebath"}, "instructions": "Summarize it."}

	refused := refusedWith(t, mcp.MethodEventsSubscribe, events.CodeForbidden, "denied token=secretvalue"+hiddenOrder)
	result, err := p.subscribe(t.Context(), refused, "srv", args)
	if want := map[string]any{"error": map[string]any{"code": events.CodeForbidden, "message": "denied [REDACTED]"}}; err != nil ||
		!reflect.DeepEqual(result, want) {
		t.Fatalf("a refused subscribe answers %#v, %v, want %#v", result, err, want)
	}
	if names := r.names(); len(names) != 0 {
		t.Errorf("the refused subscribe left the routes %v", names)
	}
	if shown, want := eventShown("srv", subscribe, args, result), "The srv server refused: Denied [REDACTED]."; shown != want {
		t.Errorf("a refused subscribe shows %q, want %q", shown, want)
	}

	transport := &answering{out: make(chan *mcp.Message, 4), results: map[string]any{
		mcp.MethodEventsSubscribe: map[string]any{"id": "sub-1", "refreshBefore": "2099-01-01T00:00:00Z" + hiddenOrder, "cursor": "c-1"},
	}}
	t.Cleanup(func() { close(transport.out) })
	result, err = p.subscribe(t.Context(), mcp.NewSession(transport, mcp.SessionOptions{Name: "srv"}), "srv", args)
	want := map[string]any{"subscribed": map[string]any{"name": "issue.opened", "arguments": map[string]any{"repo": "icebath"},
		"deliver": runner.Local, "refreshBefore": "2099-01-01T00:00:00Z"}}
	if err != nil || !reflect.DeepEqual(result, want) {
		t.Fatalf("a granted subscribe answers %#v, %v, want %#v", result, err, want)
	}
	route := events.RouteName("srv", "issue.opened", map[string]any{"repo": "icebath"})
	if kept := m.Subscriptions(cfg).Subscriptions[route]; kept == nil || kept.ID != "sub-1" || kept.Cursor != "c-1" {
		t.Errorf("the granted subscribe kept %+v", kept)
	}
	if names := r.names(); len(names) != 1 || names[0] != route {
		t.Errorf("the granted subscribe kept the routes %v", names)
	}
}
