package client

import (
	"context"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/server"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// awaited bounds a test's wait for an event that comes at once when nothing is wrong: far past what it takes on a busy computer, so it
// only limits how long a failure takes and costs nothing when the test passes.
const awaited = time.Minute

// limited returns the test's context bounded by awaited, for a call that has no deadline of its own, which a look at a control channel
// would otherwise take as its two seconds.
func limited(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), awaited)
	t.Cleanup(cancel)
	return ctx
}

// turn is how a host answers when the watch opens once.
type turn func(ctx context.Context, stream serverv1connect.ServerServiceHostingServerStream) error

// hostingScript answers ServerService.Hosting with its turns in order, and with the last turn for every later opening.
type hostingScript struct {
	serverv1connect.UnimplementedServerServiceHandler
	turns []turn
	// opened counts the watches opened so far, and open the watches open now.
	opened, open atomic.Int32
}

func (s *hostingScript) Hosting(ctx context.Context, _ *serverv1.HostingRequest, stream serverv1connect.ServerServiceHostingServerStream) error {
	s.open.Add(1)
	defer s.open.Add(-1)
	at := int(s.opened.Add(1)) - 1
	return s.turns[min(at, len(s.turns)-1)](ctx, stream)
}

// scripted returns a connection to a ServerService that answers the watch by script.
func scripted(script *hostingScript) *connect.Client {
	services := connect.NewServer()
	serverv1connect.RegisterServerServiceHandler(services, script)
	return connect.NewClient(connectinprocess.New(services))
}

// says sends events and keeps the watch open until the client closes it.
func says(events ...*serverv1.HostingEvent) turn {
	return func(ctx context.Context, stream serverv1connect.ServerServiceHostingServerStream) error {
		for _, event := range events {
			if err := stream.Send(event); err != nil {
				return err
			}
		}
		<-ctx.Done()
		return nil
	}
}

// breaks sends events and then ends the watch with err.
func breaks(err error, events ...*serverv1.HostingEvent) turn {
	return func(_ context.Context, stream serverv1connect.ServerServiceHostingServerStream) error {
		for _, event := range events {
			if err := stream.Send(event); err != nil {
				return err
			}
		}
		return err
	}
}

// received returns what Follow delivers next, and whether it delivered anything before it closed the channel, failing the test when it
// does neither within awaited.
func received(t *testing.T, left <-chan Left) (Left, bool) {
	t.Helper()
	select {
	case gone, ok := <-left:
		return gone, ok
	case <-time.After(awaited):
		t.Fatalf("Follow neither delivered nor closed within %s", awaited)
		return Left{}, false
	}
}

// eventually waits until done holds, for at most awaited. What it waits for has no event, so it is looked at until it holds.
func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(awaited); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within %s", what, awaited)
		}
	}
}

// patient is the request wait of a client that gives each look at the control channel awaited, so a host that answers slowly on a busy
// computer is still the host it is.
func patient() time.Duration {
	return awaited
}

func TestAHostThatSaysItIsLeavingIsLeft(t *testing.T) {
	for _, c := range []struct {
		name string
		last *serverv1.HostingEvent
		want Left
	}{
		{"a standalone server", &serverv1.HostingEvent{Pid: 7, Leaving: true}, Left{}},
		{"a program", &serverv1.HostingEvent{Embedded: true, Pid: 7, Leaving: true}, Left{Embedded: true}},
		{"a program a server took the folder over from", &serverv1.HostingEvent{Embedded: true, Pid: 7, Leaving: true, Replaced: true},
			Left{Embedded: true, Replaced: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			script := &hostingScript{turns: []turn{says(&serverv1.HostingEvent{Embedded: c.last.GetEmbedded(), Pid: 7}, c.last)}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			left := Follow(ctx, scripted(script), lone(t), server.Identity{Instance: "instance-a", PID: 7}, nil)
			if gone, ok := received(t, left); !ok || gone != c.want {
				t.Fatalf("Follow delivered %+v, %v, want %+v", gone, ok, c.want)
			}
			// The watch stays open, so a host that is closing waits for this client to leave.
			if open := script.open.Load(); open != 1 {
				t.Fatalf("%d watches are open once the host left, want 1", open)
			}
			cancel()
			if gone, ok := received(t, left); ok {
				t.Fatalf("Follow delivered %+v again", gone)
			}
			eventually(t, "the watch closing", func() bool { return script.open.Load() == 0 })
			if opened := script.opened.Load(); opened != 1 {
				t.Fatalf("the watch was opened %d times, want once", opened)
			}
		})
	}
}

func TestAProgramThatStopsHostingIsLeft(t *testing.T) {
	dir := lone(t)
	srv, host := hosting(t, dir)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	conn := connect.NewClient(connectinprocess.New(srv.Services()))
	left := Follow(ctx, conn, dir, srv.Identity(), nil)
	eventually(t, "the client following its host", func() bool { return host.Attached() == 1 })
	host.Leave()
	if gone, ok := received(t, left); !ok || gone != (Left{Embedded: true}) {
		t.Fatalf("Follow delivered %+v, %v, want an embedded host that left", gone, ok)
	}
	if attached := host.Attached(); attached != 1 {
		t.Fatalf("%d clients follow the host once it left, want 1 until the client leaves", attached)
	}
	cancel()
	if _, ok := received(t, left); ok {
		t.Fatal("Follow delivered more than once")
	}
	eventually(t, "the client leaving its host", func() bool { return host.Attached() == 0 })
}

func TestABrokenWatchOnTheSameHostIsOpenedAgain(t *testing.T) {
	dir := lone(t)
	srv, _ := hosting(t, dir)
	script := &hostingScript{turns: []turn{
		breaks(connect.NewError(connect.CodeUnavailable, "The connection to the host broke."), &serverv1.HostingEvent{Embedded: true}),
		says(&serverv1.HostingEvent{Embedded: true}, &serverv1.HostingEvent{Embedded: true, Leaving: true}),
	}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	began := time.Now()
	left := Follow(ctx, scripted(script), dir, srv.Identity(), patient)
	if gone, ok := received(t, left); !ok || gone != (Left{Embedded: true}) {
		t.Fatalf("Follow delivered %+v, %v, want the host that left after the watch was opened again", gone, ok)
	}
	if opened := script.opened.Load(); opened != 2 || time.Since(began) < refollow {
		t.Fatalf("the watch was opened %d times within %s, want twice with a %s pause between", opened, time.Since(began), refollow)
	}
}

func TestAHostThatIsReplacedIsLeft(t *testing.T) {
	t.Run("another server answers the folder", func(t *testing.T) {
		dir := lone(t)
		hosting(t, dir)
		script := &hostingScript{turns: []turn{
			breaks(connect.NewError(connect.CodeUnavailable, "The host is gone."), &serverv1.HostingEvent{Embedded: true, Pid: 7}),
		}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		left := Follow(ctx, scripted(script), dir, server.Identity{Instance: "instance-gone", PID: 7}, nil)
		if gone, ok := received(t, left); !ok || gone != (Left{Embedded: true}) {
			t.Fatalf("Follow delivered %+v, %v, want the host it saw last", gone, ok)
		}
		if opened := script.opened.Load(); opened != 1 {
			t.Fatalf("the watch was opened %d times, want once", opened)
		}
	})
	t.Run("nothing answers the folder", func(t *testing.T) {
		dir := lone(t)
		script := &hostingScript{turns: []turn{breaks(connect.NewError(connect.CodeUnavailable, "The host is gone."))}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		left := Follow(ctx, scripted(script), dir, server.Identity{Instance: "instance-gone", PID: 7, Embedded: true}, nil)
		if gone, ok := received(t, left); !ok || gone != (Left{Embedded: true}) {
			t.Fatalf("Follow delivered %+v, %v, want the host it attached to", gone, ok)
		}
	})
}

func TestAHostThatDoesNotReportItsHostingIsNotFollowed(t *testing.T) {
	dir := lone(t)
	srv, _ := hosting(t, dir)
	script := &hostingScript{turns: []turn{breaks(connect.NewError(connect.CodeUnimplemented, "Hosting is not served here."))}}
	left := Follow(t.Context(), scripted(script), dir, srv.Identity(), nil)
	if gone, ok := received(t, left); ok {
		t.Fatalf("Follow delivered %+v for a host that does not report its hosting", gone)
	}
	if opened := script.opened.Load(); opened != 1 {
		t.Fatalf("the watch was opened %d times, want once", opened)
	}
}

func TestAHostThatKeepsRefusingTheWatchIsNotFollowed(t *testing.T) {
	dir := lone(t)
	srv, _ := hosting(t, dir)
	script := &hostingScript{turns: []turn{
		breaks(connect.NewError(connect.CodeFailedPrecondition, "This process does not host its settings folder.")),
	}}
	began := time.Now()
	left := Follow(t.Context(), scripted(script), dir, srv.Identity(), patient)
	if gone, ok := received(t, left); ok {
		t.Fatalf("Follow delivered %+v for a host that keeps refusing the watch", gone)
	}
	if opened := script.opened.Load(); opened != hostTries || time.Since(began) < (hostTries-1)*refollow {
		t.Fatalf("the watch was opened %d times within %s, want %d times", opened, time.Since(began), hostTries)
	}
}

func TestFollowingEndsWithItsContext(t *testing.T) {
	script := &hostingScript{turns: []turn{says(&serverv1.HostingEvent{Pid: 7})}}
	ctx, cancel := context.WithCancel(t.Context())
	left := Follow(ctx, scripted(script), lone(t), server.Identity{Instance: "instance-a", PID: 7}, nil)
	eventually(t, "the watch opening", func() bool { return script.open.Load() == 1 })
	cancel()
	if gone, ok := received(t, left); ok {
		t.Fatalf("Follow delivered %+v when its context ended", gone)
	}
	eventually(t, "the watch closing", func() bool { return script.open.Load() == 0 })
}

func TestEachLookAtTheChannelIsJudgedForTheHost(t *testing.T) {
	joined := server.Identity{Instance: "instance-a", PID: 7}
	ready := server.Identity{Instance: "instance-a", PID: 7, State: server.StateReady}
	draining, other := ready, ready
	draining.State, other.Instance = server.StateDraining, "instance-b"
	readTimeout := &net.OpError{Op: "read", Net: "unix", Err: os.ErrDeadlineExceeded}
	for _, c := range []struct {
		name     string
		answered server.Identity
		err      error
		alive    bool
		want     hostLook
	}{
		{"the same host ready", ready, nil, false, lookSame},
		{"the same host stopping", draining, nil, false, lookGone},
		{"another host", other, nil, false, lookGone},
		{"a dial that ran out of time while the host lives", server.Identity{}, context.DeadlineExceeded, true, lookSilent},
		{"a read that ran out of time while the host lives", server.Identity{}, readTimeout, true, lookSilent},
		{"a read that ran out of time once the host is gone", server.Identity{}, readTimeout, false, lookGone},
		{"no channel while the host lives", server.Identity{}, server.ErrControlAbsent, true, lookUnsure},
		{"no channel once the host is gone", server.Identity{}, server.ErrControlAbsent, false, lookGone},
		{"a channel of another account while the host lives", server.Identity{}, server.ErrControlInaccessible, true, lookUnsure},
		{"a look that ended with its context", server.Identity{}, context.Canceled, true, lookUnsure},
	} {
		if said := judgeLook(joined, c.answered, c.err, c.alive); said != c.want {
			t.Errorf("%s is judged %d, want %d", c.name, said, c.want)
		}
	}
}

// A host whose channel is gone while the registry still records its process is no longer the host: both looks fail at once, and nothing
// times out.
func TestAHostWithNoChannelIsNotTheSameHost(t *testing.T) {
	dir := lone(t)
	registered(t, dir, os.Getppid())
	if sameHost(t.Context(), dir, server.Identity{Instance: "instance-a", PID: os.Getppid()}, nil) {
		t.Fatal("sameHost keeps a host whose control channel is gone")
	}
}

func TestTheSameHostIsTheOneTheClientAttachedTo(t *testing.T) {
	dir := lone(t)
	srv, host := hosting(t, dir)
	joined := srv.Identity()
	short := func() time.Duration { return time.Millisecond }
	if !sameHost(t.Context(), dir, joined, patient) || !sameHost(t.Context(), dir, joined, short) {
		t.Fatal("sameHost does not recognize the host the client attached to")
	}
	other := joined
	other.Instance = "instance-other"
	if sameHost(t.Context(), dir, other, nil) {
		t.Fatal("sameHost recognizes a host that replaced the client's host")
	}
	if sameHost(t.Context(), dir, server.Identity{}, nil) {
		t.Fatal("sameHost recognizes a host for a client that never attached")
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if sameHost(ended, dir, joined, nil) {
		t.Fatal("sameHost recognizes a host after its context ended")
	}
	host.Leave()
	if sameHost(t.Context(), dir, joined, nil) {
		t.Fatal("sameHost recognizes a host that stops hosting")
	}
	host.Close()
	if sameHost(t.Context(), dir, joined, nil) {
		t.Fatal("sameHost recognizes a host that closed")
	}
}
