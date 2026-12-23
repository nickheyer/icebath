package tools

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/events"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// routes is an in-memory test router using hooks.test webhook URLs.
type routes struct {
	mu   sync.Mutex
	kept []runner.Route
}

func (r *routes) Sources() []runner.Source { return nil }

func (r *routes) Address(_ *config.Config, name string) (string, string) {
	return "https://hooks.test/webhooks/" + name, ""
}

func (r *routes) Keep(_ context.Context, _ *config.Config, route runner.Route) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.kept = append(slices.DeleteFunc(r.kept, func(kept runner.Route) bool { return kept.Name == route.Name }), route)
	return nil
}

func (r *routes) Drop(_ context.Context, _ *config.Config, name string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	before := len(r.kept)
	r.kept = slices.DeleteFunc(r.kept, func(kept runner.Route) bool { return kept.Name == name })
	return len(r.kept) < before, nil
}

func (r *routes) Kept(*config.Config, string) ([]runner.Route, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.kept), nil
}

// names returns the stored route names.
func (r *routes) names() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, route := range r.kept {
		out = append(out, route.Name)
	}
	return out
}

// routing attaches an in-memory test router to the manager.
func routing(t *testing.T, m *Servers, cfg *config.Config) *routes {
	t.Helper()
	r := &routes{}
	host := runner.New(cfg, nil, &sessions.Registry{}, nil)
	host.Register(r)
	m.helpers.Runner = host
	return r
}

// refusing is a test MCP transport that rejects each request with a configured error.
type refusing struct {
	errors map[string]*mcp.RPCError
	out    chan *mcp.Message
}

func (r *refusing) Send(_ context.Context, msg *mcp.Message) error {
	if msg.IsRequest() {
		r.out <- &mcp.Message{JSONRPC: "2.0", ID: msg.ID, Error: r.errors[msg.Method]}
	}
	return nil
}

func (r *refusing) Receive() <-chan *mcp.Message { return r.out }
func (r *refusing) Err() error                   { return nil }
func (r *refusing) Close() error                 { return nil }
func (r *refusing) Label() string                { return "test" }

// refusedWith returns a test session with a server that rejects method with code and message.
func refusedWith(t *testing.T, method string, code int, message string) *mcp.Session {
	t.Helper()
	transport := &refusing{out: make(chan *mcp.Message, 4), errors: map[string]*mcp.RPCError{method: {Code: code, Message: message}}}
	t.Cleanup(func() { close(transport.out) })
	return mcp.NewSession(transport, mcp.SessionOptions{Name: "srv"})
}

// subscribed seeds a subscription in the profile's event state for testing.
func subscribed(t *testing.T, m *Servers, cfg *config.Config, sub *events.Subscription) {
	t.Helper()
	if err := m.changeEvents(t.Context(), cfg, func(state *events.State) error {
		state.Subscriptions[sub.Route] = sub
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestFailedRefreshKeepsServerTextSafe verifies that failedRefresh redacts secrets and strips TAG characters in stored and logged errors.
func TestFailedRefreshKeepsServerTextSafe(t *testing.T) {
	m, cfg, _ := managed(t, "")
	sub := &events.Subscription{Route: events.RouteName("srv", "issue.opened", nil), Server: "srv", Event: "issue.opened"}
	subscribed(t, m, cfg, sub)
	out := logged(t)
	now := time.Now()
	retry := m.pool(cfg).failedRefresh(t.Context(), "srv", sub.Route, errors.New("refused\ntoken=secretvalue"+hiddenOrder), now)
	kept := m.Subscriptions(cfg).Subscriptions[sub.Route]
	if kept == nil || kept.Tries != 1 || kept.Problem != "refused [REDACTED]" || !retry.Equal(now.Add(events.MinWait)) {
		t.Fatalf("failedRefresh = %+v, retry = %v", kept, retry)
	}
	fields := record(t, out, "MCP events: refreshing event subscription "+sub.Route+" failed (attempt 1, next in")
	if fields["error"] != "refused\n[REDACTED]" || fields["server"] != "srv" {
		t.Errorf("logged fields = %v", fields)
	}
	if line := out.String(); strings.Contains(line, "secretvalue") || tagged(line) {
		t.Errorf("log leaked credential or TAG character: %q", line)
	}
}

// TestRefusedRefreshTellsServerTextSafely verifies that terminal refresh rejections delete the subscription and route while redacting server text.
func TestRefusedRefreshTellsServerTextSafely(t *testing.T) {
	m, cfg, _ := managed(t, "")
	r := routing(t, m, cfg)
	p := m.pool(cfg)
	sub := &events.Subscription{Route: events.RouteName("srv", "issue.opened", nil), Server: "srv", Event: "issue.opened"}
	subscribed(t, m, cfg, sub)
	if err := r.Keep(t.Context(), cfg, runner.Route{Name: sub.Route, Owner: Owner}); err != nil {
		t.Fatal(err)
	}
	router, err := m.router()
	if err != nil {
		t.Fatal(err)
	}
	session := refusedWith(t, mcp.MethodEventsSubscribe, events.CodeForbidden, "denied\ntoken=secretvalue"+hiddenOrder)
	out := logged(t)
	if due := p.renew(t.Context(), newServer(p, &spec{Name: "srv", Timeout: 5 * time.Second}), session, router, sub.Route); !due.Equal(events.Never()) {
		t.Errorf("renew returned due %v, want Never", due)
	}
	if m.Subscriptions(cfg).Subscriptions[sub.Route] != nil || len(r.names()) != 0 {
		t.Errorf("rejected subscription or routes still present: %v", r.names())
	}
	want := "MCP server 'srv' rejected the subscription to 'issue.opened' (denied [REDACTED]), so it ended. Subscribe again to keep " +
		"receiving these events."
	record(t, out, want)
	if line := out.String(); strings.Contains(line, "secretvalue") || tagged(line) {
		t.Errorf("rejection log leaked credential or TAG character: %q", line)
	}
}

// TestTakeKeepsServerTextSafe verifies that Take strips TAG characters from event content while preserving raw delivery IDs and cursors, and redacts termination reasons.
func TestTakeKeepsServerTextSafe(t *testing.T) {
	m, cfg, _ := managed(t, "")
	x := "\U000E0041"
	sub := &events.Subscription{Route: events.RouteName("srv", "issue.opened", nil), Server: "srv", Event: "issue.opened",
		Instructions: "Summarize it."}
	subscribed(t, m, cfg, sub)
	route := runner.Route{Name: sub.Route, Owner: Owner}
	taker := m.Subscribing()

	taken := taker.Take(t.Context(), cfg, route, map[string]any{"eventId": "evt-1" + x, "timestamp": "2026-12-08T12:00:00Z" + hiddenOrder,
		"cursor": "c-1" + x, "data": map[string]any{"title": "Fix it" + hiddenOrder, "label" + x: "bug"}})
	if taken.ID != "mcp-event:evt-1"+x {
		t.Errorf("taken.ID = %q", taken.ID)
	}
	if !strings.Contains(taken.Text, "(event evt-1 at 2026-12-08T12:00:00Z)") || !strings.Contains(taken.Text, `"label": "bug"`) ||
		!strings.Contains(taken.Text, `"title": "Fix it"`) || !strings.HasSuffix(taken.Text, "Summarize it.") || tagged(taken.Text) {
		t.Errorf("taken.Text = %q", taken.Text)
	}
	if kept := m.Subscriptions(cfg).Subscriptions[sub.Route]; kept == nil || kept.Cursor != "c-1"+x || kept.Deliveries != 1 {
		t.Errorf("stored subscription = %+v", kept)
	}

	out := logged(t)
	taken = taker.Take(t.Context(), cfg, route, map[string]any{"type": events.Terminated,
		"error": map[string]any{"message": "revoked\ntoken=secretvalue" + hiddenOrder, "code": "E" + hiddenOrder}})
	if want := "Server ended subscription: revoked [REDACTED] (code E)"; !taken.Ended || taken.Display != want {
		t.Errorf("termination display = %q (ended %t), want %q", taken.Display, taken.Ended, want)
	}
	if want := "MCP server 'srv' ended the subscription to 'issue.opened': revoked [REDACTED] (code E). Subscribe again to keep " +
		"receiving these events."; taken.Tell != want {
		t.Errorf("termination notice = %q, want %q", taken.Tell, want)
	}
	record(t, out, "MCP server ended event subscription: revoked [REDACTED] (code E)")
	if line := out.String(); strings.Contains(line, "secretvalue") || tagged(line) {
		t.Errorf("termination log leaked credential or TAG character: %q", line)
	}
	if m.Subscriptions(cfg).Subscriptions[sub.Route] != nil {
		t.Error("terminated subscription was not deleted")
	}
}
