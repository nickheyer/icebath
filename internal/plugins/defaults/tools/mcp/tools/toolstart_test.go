package tools

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestServerToolStartsOnlyOnceAllowed runs a write-capable tool of a connected server through a registry: on an untrusted server whose
// approval the user denies and then gives, and on a trusted server past its spending limit whose single-call question the user declines
// and then accepts. It checks that a Starter hears of each refused call never and of each allowed call exactly once, and that only the
// allowed calls reach the server.
func TestServerToolStartsOnlyOnceAllowed(t *testing.T) {
	m, cfg, _ := managed(t, "")
	p := m.pool(cfg)
	costs, err := parseCosts("srv", map[string]any{"tool_costs": map[string]any{"write_a": 5}, "spend_limit": 1})
	if err != nil || costs == nil {
		t.Fatalf("parseCosts = %v, %v, want a policy", costs, err)
	}
	sent := 0
	transport := &counting{answering: answering{out: make(chan *mcp.Message, 8), results: map[string]any{
		mcp.MethodToolsCall: map[string]any{"content": []any{map[string]any{"type": "text", "text": "done"}}},
	}}, sent: &sent}
	t.Cleanup(func() { close(transport.out) })
	session := mcp.NewSession(transport, mcp.SessionOptions{Name: "srv"})
	tool := &mcp.Tool{Name: "write_a", InputSchema: map[string]any{"type": "object", "properties": map[string]any{}}}
	starts := heard{}
	registry := &tools.Registry{}
	registry.Register(starts)
	for _, tc := range []struct {
		name    string
		spec    *spec
		env     *tools.Env
		allowed bool
	}{
		{"untrusted, denied", &spec{Name: "srv", Timeout: time.Minute, Trust: TrustUntrusted}, &tools.Env{Config: cfg,
			Approve: func(context.Context, string, string) error { return errors.New("The user denied this action.") }}, false},
		{"untrusted, approved", &spec{Name: "srv", Timeout: time.Minute, Trust: TrustUntrusted}, &tools.Env{Config: cfg,
			Approve: func(context.Context, string, string) error { return nil }}, true},
		{"over the limit, declined", &spec{Name: "srv", Timeout: time.Minute, Costs: costs}, &tools.Env{Config: cfg,
			Clarify: spending("Don't run it")}, false},
		{"over the limit, run once", &spec{Name: "srv", Timeout: time.Minute, Costs: costs}, &tools.Env{Config: cfg,
			Clarify: spending("Run it once")}, true},
	} {
		srv := newServer(p, tc.spec)
		srv.session = session
		p.mu.Lock()
		p.servers["srv"] = srv
		p.mu.Unlock()
		def := p.toolDef(srv, tc.spec, tool)
		before := sent
		registry.Whole(t.Context(), def, &tools.Call{Name: def.Name, ToolCallID: tc.name, SessionID: "sess-1", Args: map[string]any{},
			Env: tc.env})
		want, reached := 0, sent > before
		if tc.allowed {
			want = 1
		}
		if starts[tc.name] != want || reached != tc.allowed {
			t.Fatalf("%s: heard %d starts and reached the server %t, want %d and %t", tc.name, starts[tc.name], reached, want, tc.allowed)
		}
	}
}

// counting is an answering transport that counts the tool calls sent to it.
type counting struct {
	answering
	sent *int
}

func (c *counting) Send(ctx context.Context, msg *mcp.Message) error {
	if msg.IsRequest() && msg.Method == mcp.MethodToolsCall {
		*c.sent++
	}
	return c.answering.Send(ctx, msg)
}

// spending returns a Clarify that answers the spending-limit question with choice.
func spending(choice string) func(context.Context, []tools.Question) (tools.Reply, error) {
	return func(context.Context, []tools.Question) (tools.Reply, error) {
		return tools.Reply{Answers: map[string][]string{"spend": {choice}}, Outcome: tools.Submitted}, nil
	}
}
