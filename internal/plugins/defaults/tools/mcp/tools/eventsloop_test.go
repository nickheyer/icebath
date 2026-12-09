package tools

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/events"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// routes is a router that keeps the routes in memory, each one reachable at an address on hooks.test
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

// names returns the names of the routes kept
func (r *routes) names() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, route := range r.kept {
		out = append(out, route.Name)
	}
	return out
}

// routing gives the manager a runner host whose routes the router returned keeps
func routing(t *testing.T, m *Manager, cfg *config.Config) *routes {
	t.Helper()
	r := &routes{}
	host := runner.New(cfg, nil, &sessions.Registry{}, nil)
	host.Register(r)
	m.helpers.Runner = host
	return r
}

// refusing is an MCP transport that refuses each request with the error set for its method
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

// refusedWith returns a session whose server refuses every request of the method with the code and the message
func refusedWith(t *testing.T, method string, code int, message string) *mcp.Session {
	t.Helper()
	transport := &refusing{out: make(chan *mcp.Message, 4), errors: map[string]*mcp.RPCError{method: {Code: code, Message: message}}}
	t.Cleanup(func() { close(transport.out) })
	return mcp.NewSession(transport, mcp.SessionOptions{Name: "srv"})
}

// subscribed keeps the subscription in the profile's event state, as a subscribe made before the test did
func subscribed(t *testing.T, m *Manager, cfg *config.Config, sub *events.Subscription) {
	t.Helper()
	if err := m.changeEvents(t.Context(), cfg, func(state *events.State) error {
		state.Subscriptions[sub.Route] = sub
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestFailedRefreshKeepsServerTextSafe checks the failure that a refresh keeps for /mcp-events, the status rows and the doctor, and the
// log line of it: both show the failure on its line without the credential and the TAG characters that the server put in it.
func TestFailedRefreshKeepsServerTextSafe(t *testing.T) {
	m, cfg, _ := managed(t, "")
	sub := &events.Subscription{Route: events.RouteName("srv", "issue.opened", nil), Server: "srv", Event: "issue.opened"}
	subscribed(t, m, cfg, sub)
	out := logged(t)
	now := time.Now()
	retry := m.pool(cfg).failedRefresh(t.Context(), "srv", sub.Route, errors.New("refused\ntoken=secretvalue"+hiddenOrder), now)
	kept := m.Subscriptions(cfg).Subscriptions[sub.Route]
	if kept == nil || kept.Tries != 1 || kept.Problem != "refused [REDACTED]" || !retry.Equal(now.Add(events.MinWait)) {
		t.Fatalf("the failed refresh kept %+v and retries at %v", kept, retry)
	}
	fields := record(t, out, "MCP events: refreshing event subscription "+sub.Route+" failed (attempt 1, next in")
	if fields["error"] != "refused\n[REDACTED]" || fields["server"] != "srv" {
		t.Errorf("the failed refresh logs %v", fields)
	}
	if line := out.String(); strings.Contains(line, "secretvalue") || tagged(line) {
		t.Errorf("the failed refresh logs the credential or a TAG character: %q", line)
	}
}

// TestRefusedRefreshTellsServerTextSafely checks the refusal for good of a refresh against upstream refresh_server_subscriptions: the
// subscription and its route are removed, and the notice of it shows the server's message without the credential and the TAG characters.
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
	if due := p.renew(t.Context(), newServer(p, &spec{Name: "srv", Timeout: 5 * time.Second}), session, router, sub.Route); !due.Equal(events.Never) {
		t.Errorf("the refused subscription comes due at %v", due)
	}
	if m.Subscriptions(cfg).Subscriptions[sub.Route] != nil || len(r.names()) != 0 {
		t.Errorf("the refused subscription is kept, with the routes %v", r.names())
	}
	want := "MCP server 'srv' refused the subscription to 'issue.opened' (denied [REDACTED]), so it ended. Subscribe again to keep " +
		"receiving these events."
	record(t, out, want)
	if line := out.String(); strings.Contains(line, "secretvalue") || tagged(line) {
		t.Errorf("the refusal logs the credential or a TAG character: %q", line)
	}
}

// TestTakeKeepsServerTextSafe checks what the route of a subscription makes of what the server posts. An occurrence runs with its id,
// time and data without TAG characters, while the cursor and the id that makes a resent event the same stay as the server sent them. An
// end tells the server's reason without the credential and the TAG characters, as upstream's notice tells it.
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
		t.Errorf("the occurrence has the id %q", taken.ID)
	}
	if !strings.Contains(taken.Text, "(event evt-1 at 2026-12-08T12:00:00Z)") || !strings.Contains(taken.Text, `"label": "bug"`) ||
		!strings.Contains(taken.Text, `"title": "Fix it"`) || !strings.HasSuffix(taken.Text, "Summarize it.") || tagged(taken.Text) {
		t.Errorf("the occurrence runs with %q", taken.Text)
	}
	if kept := m.Subscriptions(cfg).Subscriptions[sub.Route]; kept == nil || kept.Cursor != "c-1"+x || kept.Deliveries != 1 {
		t.Errorf("the occurrence kept %+v", kept)
	}

	out := logged(t)
	taken = taker.Take(t.Context(), cfg, route, map[string]any{"type": events.Terminated,
		"error": map[string]any{"message": "revoked\ntoken=secretvalue" + hiddenOrder, "code": "E" + hiddenOrder}})
	if want := "The server ended the subscription: revoked [REDACTED] (code E)"; !taken.Ended || taken.Display != want {
		t.Errorf("the end shows %q (ended %t), want %q", taken.Display, taken.Ended, want)
	}
	if want := "MCP server 'srv' ended the subscription to 'issue.opened': revoked [REDACTED] (code E). Subscribe again to keep " +
		"receiving these events."; taken.Tell != want {
		t.Errorf("the end tells %q, want %q", taken.Tell, want)
	}
	record(t, out, "MCP server ended an event subscription: revoked [REDACTED] (code E)")
	if line := out.String(); strings.Contains(line, "secretvalue") || tagged(line) {
		t.Errorf("the end logs the credential or a TAG character: %q", line)
	}
	if m.Subscriptions(cfg).Subscriptions[sub.Route] != nil {
		t.Error("the subscription the server ended is kept")
	}
}
