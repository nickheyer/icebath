package tools

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/events"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestEventTypesKeepNamesExact verifies that list_event_types strips Unicode TAG characters while preserving exact event names, schema keys, and numeric formats.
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
		t.Fatalf("list_event_types = %#v, %v, want %#v", got, err, want)
	}
}

// TestEventTypeWithoutAnObject verifies TAG stripping on non-object event type values.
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
			t.Errorf("eventType(%#v) = %#v, want %#v", c.in, got, c.want)
		}
	}
}

// TestRefusalKeepsServerTextSafe verifies that rpcRefusal redacts secrets, strips TAG characters, and preserves numeric precision.
func TestRefusalKeepsServerTextSafe(t *testing.T) {
	x := "\U000E0041"
	data := `{"reason":"bad token=secretvalue` + hiddenOrder + `","limit":12345678901234567890,"items":["x` + x + `",true,null],` +
		`"note` + x + `":"n"}`
	got := rpcRefusal(&mcp.RPCError{Code: events.CodeForbidden, Message: "denied token=secretvalue" + hiddenOrder, Data: json.RawMessage(data)})
	want := map[string]any{"code": events.CodeForbidden, "message": "denied [REDACTED]", "data": map[string]any{"reason": "bad [REDACTED]",
		"limit": json.Number("12345678901234567890"), "items": []any{"x", true, nil}, "note": "n"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rpcRefusal = %#v, want %#v", got, want)
	}
	for _, empty := range []json.RawMessage{nil, json.RawMessage("null")} {
		if got := rpcRefusal(&mcp.RPCError{Code: -32603, Message: "failed", Data: empty}); !reflect.DeepEqual(got,
			map[string]any{"code": -32603, "message": "failed"}) {
			t.Errorf("rpcRefusal with data %q = %#v", empty, got)
		}
	}
}

// TestSubscribeKeepsServerTextSafe verifies route rollback on refusal and TAG stripping on successful subscription.
func TestSubscribeKeepsServerTextSafe(t *testing.T) {
	m, cfg, _ := managed(t, "")
	r := routing(t, m, cfg)
	p := m.pool(cfg)
	args := map[string]any{"name": "issue.opened", "arguments": map[string]any{"repo": "icebath"}, "instructions": "Summarize it."}

	refused := refusedWith(t, mcp.MethodEventsSubscribe, events.CodeForbidden, "denied token=secretvalue"+hiddenOrder)
	result, err := p.subscribe(t.Context(), refused, "srv", args)
	if want := map[string]any{"error": map[string]any{"code": events.CodeForbidden, "message": "denied [REDACTED]"}}; err != nil ||
		!reflect.DeepEqual(result, want) {
		t.Fatalf("refused subscribe = %#v, %v, want %#v", result, err, want)
	}
	if names := r.names(); len(names) != 0 {
		t.Errorf("refused subscribe left routes %v", names)
	}
	if shown, want := eventShown("srv", subscribe, args, result), "Server srv refused: Denied [REDACTED]."; shown != want {
		t.Errorf("refused subscribe display = %q, want %q", shown, want)
	}

	transport := &answering{out: make(chan *mcp.Message, 4), results: map[string]any{
		mcp.MethodEventsSubscribe: map[string]any{"id": "sub-1", "refreshBefore": "2099-01-01T00:00:00Z" + hiddenOrder, "cursor": "c-1"},
	}}
	t.Cleanup(func() { close(transport.out) })
	result, err = p.subscribe(t.Context(), mcp.NewSession(transport, mcp.SessionOptions{Name: "srv"}), "srv", args)
	want := map[string]any{"subscribed": map[string]any{"name": "issue.opened", "arguments": map[string]any{"repo": "icebath"},
		"deliver": runner.Local, "refreshBefore": "2099-01-01T00:00:00Z"}}
	if err != nil || !reflect.DeepEqual(result, want) {
		t.Fatalf("granted subscribe = %#v, %v, want %#v", result, err, want)
	}
	route := events.RouteName("srv", "issue.opened", map[string]any{"repo": "icebath"})
	if kept := m.Subscriptions(cfg).Subscriptions[route]; kept == nil || kept.ID != "sub-1" || kept.Cursor != "c-1" {
		t.Errorf("stored subscription = %+v", kept)
	}
	if names := r.names(); len(names) != 1 || names[0] != route {
		t.Errorf("stored routes = %v", names)
	}
}

// heard counts the starts a Starter registrant hears of, by tool call ID.
type heard map[string]int

func (h heard) Tools() []tools.Def { return nil }

func (h heard) Starting(_ context.Context, call *tools.Call) { h[call.ToolCallID]++ }

// TestSubscribeStartsOnlyOnceConsented runs the subscribe utility of a connected server through a registry, once with the user
// declining the subscription and once with the user approving it, then the unsubscribe utility, which asks nothing. It checks that a
// Starter hears of the declined call never and of the other two exactly once, and that only the approved call subscribes.
func TestSubscribeStartsOnlyOnceConsented(t *testing.T) {
	m, cfg, _ := managed(t, "")
	r := routing(t, m, cfg)
	p := m.pool(cfg)
	s := &spec{Name: "srv", Timeout: time.Minute}
	s.Elicitation.Timeout = time.Minute
	transport := &answering{out: make(chan *mcp.Message, 4), results: map[string]any{
		mcp.MethodEventsSubscribe:   map[string]any{"id": "sub-1", "cursor": "c-1"},
		mcp.MethodEventsUnsubscribe: map[string]any{},
	}}
	t.Cleanup(func() { close(transport.out) })
	srv := newServer(p, s)
	srv.session = mcp.NewSession(transport, mcp.SessionOptions{Name: "srv"})
	p.mu.Lock()
	p.servers["srv"] = srv
	p.mu.Unlock()
	defs := map[string]tools.Def{}
	for _, u := range utilities() {
		defs[u.key] = p.utilityDef(srv, s, u)
	}
	starts := heard{}
	registry := &tools.Registry{}
	registry.Register(starts)
	run := func(key, id, answer string, args map[string]any) {
		clarify := func(context.Context, []tools.Question) (tools.Reply, error) {
			return tools.Reply{Answers: map[string][]string{"subscribe": {answer}}, Outcome: tools.Submitted}, nil
		}
		def := defs[key]
		registry.Whole(t.Context(), def, &tools.Call{Name: def.Name, ToolCallID: id, SessionID: "sess-1", Args: args,
			Env: &tools.Env{Config: cfg, Clarify: clarify}})
	}
	route := events.RouteName("srv", "issue.opened", map[string]any{"repo": "icebath"})
	args := map[string]any{"name": "issue.opened", "arguments": map[string]any{"repo": "icebath"}, "instructions": "Summarize it."}
	run(subscribe, "call-declined", "Decline", args)
	if starts["call-declined"] != 0 || m.Subscriptions(cfg).Subscriptions[route] != nil || len(r.names()) != 0 {
		t.Fatalf("declined subscribe: heard %d starts, subscription %+v, routes %v; want none", starts["call-declined"],
			m.Subscriptions(cfg).Subscriptions[route], r.names())
	}
	run(subscribe, "call-approved", "Subscribe", args)
	if starts["call-approved"] != 1 || m.Subscriptions(cfg).Subscriptions[route] == nil {
		t.Fatalf("approved subscribe: heard %d starts, subscription %+v; want one start and the subscription kept",
			starts["call-approved"], m.Subscriptions(cfg).Subscriptions[route])
	}
	run(unsubscribe, "call-unsubscribed", "", map[string]any{"name": "issue.opened", "arguments": map[string]any{"repo": "icebath"}})
	if starts["call-unsubscribed"] != 1 || m.Subscriptions(cfg).Subscriptions[route] != nil {
		t.Fatalf("unsubscribe: heard %d starts, subscription %+v; want one start and the subscription gone", starts["call-unsubscribed"],
			m.Subscriptions(cfg).Subscriptions[route])
	}
}
