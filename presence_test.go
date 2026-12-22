package icebath

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/server"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// gating is a transport over a connection that keeps every activity report a client sends, in order, and holds each until the test lets
// the reports through. Every other call passes untouched.
type gating struct {
	inner   *connect.Client
	reports *inbox[*serverv1.ActivityRequest]
	// pass is closed once the reports go through
	pass chan struct{}
	once sync.Once
}

// newGating returns a gating transport over inner whose reports wait until open.
func newGating(inner *connect.Client) *gating {
	return &gating{inner: inner, reports: newInbox[*serverv1.ActivityRequest](), pass: make(chan struct{})}
}

func (g *gating) NewClientStream(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
	stream, err := g.inner.CallClientStream(ctx, spec)
	if err != nil || spec.Procedure != serverv1connect.ServerServiceActivityProcedure {
		return stream, err
	}
	return &gated{ClientStream: stream, g: g}, nil
}

// open lets every report through from now on.
func (g *gating) open() {
	g.once.Do(func() { close(g.pass) })
}

// gated is an activity call a gating transport holds.
type gated struct {
	connect.ClientStream
	g *gating
}

func (s *gated) Send(msg any) error {
	if report, ok := msg.(*serverv1.ActivityRequest); ok {
		s.g.reports.put(proto.CloneOf(report))
		<-s.g.pass
	}
	return s.ClientStream.Send(msg)
}

// enterGated moves c to a new connection to srv whose reports gating keeps, the way a client made with Connect moves, and returns it.
func enterGated(t *testing.T, c *Client, srv *Server) *gating {
	t.Helper()
	g := newGating(client.InProcess(srv.e.Services, c.id))
	on := newTarget(inProcess, connect.NewClient(g), nil)
	on.embedded = srv.e
	if err := c.enter(timed(t), on, c.Reach(), "This client reaches the icebath server inside this test through a connection that keeps "+
		"its activity reports.", c.sw.current() == nil); err != nil {
		t.Fatalf("a client on a connection that keeps its reports could not say hello: %v", err)
	}
	return g
}

// activityReportedInOrder verifies that a window's reports go out one at a time and in order, that the newest report replaces the ones
// that waited behind a report under way, that a report equal to the last one sent is dropped, that a report keeps to the sessions the
// server takes, and that the last report goes out again on the server the client reaches after a move.
func activityReportedInOrder(t *testing.T, j *journey) {
	srv := j.srv
	ctx := timed(t)
	c := newClient(ClientOptions{}, srv.Dir())
	t.Cleanup(func() { c.Close() })
	g := enterGated(t, c, srv)
	p := c.Presence(ctx, func(err error) { t.Errorf("a report failed: %v", err) })
	named := func(sessions ...string) func(*serverv1.ActivityRequest) bool {
		return func(report *serverv1.ActivityRequest) bool { return slices.Equal(report.GetSessions(), sessions) }
	}
	p.Report(Activity{Sessions: []string{"first"}})
	g.reports.await(t, "the first report", named("first"))
	p.Report(Activity{Sessions: []string{"second"}})
	p.Report(Activity{Sessions: []string{"third"}})
	g.open()
	g.reports.await(t, "the newest report after the first", named("third"))
	p.Report(Activity{Sessions: []string{"third"}})
	many := []string{strings.Repeat("x", PresenceIDMost+1)}
	for i := range PresenceSessionsMost + 4 {
		many = append(many, "session-"+strings.Repeat("a", i+1))
	}
	p.Report(Activity{Sessions: many})
	kept := g.reports.await(t, "the report of many sessions", func(report *serverv1.ActivityRequest) bool {
		return len(report.GetSessions()) > 1
	})
	if len(kept.GetSessions()) != PresenceSessionsMost || kept.GetSessions()[0] != many[1] || kept.GetBasis() != BasisWindow {
		t.Errorf("the report named %d sessions from %q with basis %q, want the first %d the server takes, measured in the window",
			len(kept.GetSessions()), kept.GetSessions()[0], kept.GetBasis(), PresenceSessionsMost)
	}
	reports := g.reports.all()
	if len(reports) != 3 || !named("third")(reports[1]) {
		t.Errorf("the reports went out as %v, want the first, the newest of those that waited, then the one of many sessions", reports)
	}
	moved := enterGated(t, c, srv)
	moved.open()
	again := moved.reports.await(t, "the last report on the new connection", func(*serverv1.ActivityRequest) bool { return true })
	if len(again.GetSessions()) != PresenceSessionsMost {
		t.Errorf("after the move the server got %v, want the last report again", again.GetSessions())
	}
	c.Close()
	p.Wait()
}

// TestThePresenceLimitsAreTheServers verifies that the limits a report keeps to are the server's own.
func TestThePresenceLimitsAreTheServers(t *testing.T) {
	if PresenceIDMost != server.PresenceIDMost || PresenceSessionsMost != server.PresenceSessionsMost {
		t.Errorf("the limits are %d characters and %d sessions, want the server's %d and %d", PresenceIDMost, PresenceSessionsMost,
			server.PresenceIDMost, server.PresenceSessionsMost)
	}
}
