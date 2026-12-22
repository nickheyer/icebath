package icebath

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/client"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// counting is a server a switching transport gives calls to: it counts the pings it answers, holds a ping while hold is set, and keeps a
// Hosting stream open until the caller leaves.
type counting struct {
	serverv1connect.UnimplementedServerServiceHandler
	pings atomic.Int32
	// released is set once the client let the target of this server go for good, after which no call may arrive
	released atomic.Bool
	late     atomic.Int32
	// hold, when set, keeps each ping until it is closed, and held tells that a ping is held
	hold chan struct{}
	held chan struct{}
	// watching tells that a Hosting stream opened
	watching chan struct{}
}

func (c *counting) Ping(ctx context.Context, _ *serverv1.PingRequest) (*serverv1.PingResponse, error) {
	if c.released.Load() {
		c.late.Add(1)
	}
	if c.hold != nil {
		c.held <- struct{}{}
		select {
		case <-c.hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	c.pings.Add(1)
	return &serverv1.PingResponse{Pong: true}, nil
}

func (c *counting) Hosting(ctx context.Context, _ *serverv1.HostingRequest, out serverv1connect.ServerServiceHostingServerStream) error {
	if err := out.SendHeaders(); err != nil {
		return err
	}
	if c.watching != nil {
		c.watching <- struct{}{}
	}
	<-ctx.Done()
	return nil
}

// countingTarget returns a target that reaches handler in this process, with the identity id.
func countingTarget(handler *counting, id *client.Identity) *target {
	services := connect.NewServer()
	serverv1connect.RegisterServerServiceHandler(services, handler)
	return newTarget(inProcess, client.InProcess(func() *connect.Server { return services }, id), nil)
}

// TestAStreamOnTheTargetLeftEndsAndTheNextCallReachesTheNext verifies that a move ends the streams open on the server the client left
// with Unavailable and ErrMoved, that the program opens them again on the next server, and that calls go there from then on.
func TestAStreamOnTheTargetLeftEndsAndTheNextCallReachesTheNext(t *testing.T) {
	ctx := timed(t)
	id := client.NewIdentity("")
	first, second := &counting{watching: make(chan struct{}, 1)}, &counting{watching: make(chan struct{}, 1)}
	sw := &switching{}
	sw.swap(countingTarget(first, id))
	conn := connect.NewClient(sw)
	servers := serverv1connect.NewServerServiceClient(conn)
	stream, err := servers.Hosting(ctx, &serverv1.HostingRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	select {
	case <-first.watching:
	case <-ctx.Done():
		t.Fatal("the stream never reached the first server")
	}
	left := sw.swap(countingTarget(second, id))
	settled := make(chan struct{})
	go func() {
		defer close(settled)
		left.depart(false)()
	}()
	_, err = stream.Receive()
	if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, ErrMoved) {
		t.Fatalf("the stream on the server the client left ended with %v, want Unavailable with ErrMoved", err)
	}
	select {
	case <-settled:
	case <-ctx.Done():
		t.Fatal("the target the client left never settled")
	}
	if _, err := servers.Ping(ctx, &serverv1.PingRequest{}); err != nil {
		t.Fatalf("a ping after the move failed: %v", err)
	}
	if first.pings.Load() != 0 || second.pings.Load() != 1 {
		t.Errorf("pings reached the first server %d times and the next %d times, want 0 and 1", first.pings.Load(), second.pings.Load())
	}
	again, err := servers.Hosting(ctx, &serverv1.HostingRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	select {
	case <-second.watching:
	case <-ctx.Done():
		t.Fatal("the stream opened again never reached the next server")
	}
}

// TestAUnaryCallFinishesOnTheServerItWentTo verifies that a unary call running while the client moves gets its answer from the server it
// went to, and that the target the client left closes only after that answer came back.
func TestAUnaryCallFinishesOnTheServerItWentTo(t *testing.T) {
	ctx := timed(t)
	id := client.NewIdentity("")
	first := &counting{hold: make(chan struct{}), held: make(chan struct{}, 1)}
	sw := &switching{}
	sw.swap(countingTarget(first, id))
	servers := serverv1connect.NewServerServiceClient(connect.NewClient(sw))
	answered := make(chan error, 1)
	go func() {
		_, err := servers.Ping(ctx, &serverv1.PingRequest{})
		answered <- err
	}()
	select {
	case <-first.held:
	case <-ctx.Done():
		t.Fatal("the ping never reached the first server")
	}
	left := sw.swap(countingTarget(&counting{}, id))
	settled := make(chan struct{})
	go func() {
		defer close(settled)
		left.depart(false)()
	}()
	select {
	case <-settled:
		t.Fatal("the target the client left settled while a call on it still ran")
	case err := <-answered:
		t.Fatalf("the held ping returned %v before the first server answered it", err)
	default:
	}
	close(first.hold)
	select {
	case err := <-answered:
		if err != nil {
			t.Fatalf("the ping that ran while the client moved failed: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("the held ping never returned")
	}
	select {
	case <-settled:
	case <-ctx.Done():
		t.Fatal("the target the client left never settled after its last call ended")
	}
}

// TestConcurrentCallsNeverReachATargetLeftForGood verifies that calls made from many goroutines while the client moves again and again
// all get an answer, and that none of them arrives at a server after the client let its target go for good.
func TestConcurrentCallsNeverReachATargetLeftForGood(t *testing.T) {
	ctx := timed(t)
	id := client.NewIdentity("")
	sw := &switching{}
	handlers := []*counting{{}}
	sw.swap(countingTarget(handlers[0], id))
	servers := serverv1connect.NewServerServiceClient(connect.NewClient(sw))
	stop := make(chan struct{})
	var callers sync.WaitGroup
	var failed atomic.Int32
	for range 8 {
		callers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := servers.Ping(ctx, &serverv1.PingRequest{}); err != nil {
					failed.Add(1)
					t.Errorf("a ping during the moves failed: %v", err)
					return
				}
			}
		})
	}
	for range 25 {
		next := &counting{}
		handlers = append(handlers, next)
		left := sw.swap(countingTarget(next, id))
		left.depart(false)()
		handlers[len(handlers)-2].released.Store(true)
	}
	close(stop)
	callers.Wait()
	answered := int32(0)
	for i, handler := range handlers {
		answered += handler.pings.Load()
		if late := handler.late.Load(); late > 0 {
			t.Errorf("%d pings reached server %d after the client let it go for good", late, i)
		}
	}
	if answered == 0 && failed.Load() == 0 {
		t.Error("no ping was answered during the moves")
	}
}

// TestAClosedTransportRefusesEveryCall verifies that a call through a closed client fails with Unavailable and ErrClosed, and that a call
// still running when the client closes ends the same way.
func TestAClosedTransportRefusesEveryCall(t *testing.T) {
	ctx := timed(t)
	id := client.NewIdentity("")
	first := &counting{hold: make(chan struct{}), held: make(chan struct{}, 1)}
	sw := &switching{}
	sw.swap(countingTarget(first, id))
	servers := serverv1connect.NewServerServiceClient(connect.NewClient(sw))
	answered := make(chan error, 1)
	go func() {
		_, err := servers.Ping(ctx, &serverv1.PingRequest{})
		answered <- err
	}()
	select {
	case <-first.held:
	case <-ctx.Done():
		t.Fatal("the ping never reached the server")
	}
	sw.shut().depart(true)()
	select {
	case err := <-answered:
		if connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, ErrClosed) {
			t.Errorf("a ping running when the client closed ended with %v, want Unavailable with ErrClosed", err)
		}
	case <-ctx.Done():
		t.Fatal("the ping running when the client closed never ended")
	}
	if _, err := servers.Ping(ctx, &serverv1.PingRequest{}); connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, ErrClosed) {
		t.Errorf("a ping through the closed client = %v, want Unavailable with ErrClosed", err)
	}
}

// TestTheClientsOwnCausesArriveInTheirPublicForms verifies that a timed-out call and a silent stream carry the package's TimedOut and
// Silent, so a program finds them with errors.As.
func TestTheClientsOwnCausesArriveInTheirPublicForms(t *testing.T) {
	timed := &client.TimedOut{Procedure: serverv1connect.ServerServicePingProcedure, Wait: 5 * time.Second, Changes: true}
	err := public(connect.NewError(connect.CodeDeadlineExceeded, timed.Error()).WithCause(timed), nil)
	said, ok := errors.AsType[*TimedOut](err)
	switch {
	case !ok:
		t.Fatalf("a timed-out call ended with %v, which carries no TimedOut", err)
	case said.Procedure != timed.Procedure || said.Wait != timed.Wait || !said.Changes:
		t.Errorf("TimedOut = %+v, want the call's procedure, wait and change", said)
	case connect.CodeOf(err) != connect.CodeDeadlineExceeded || said.Error() != timed.Error():
		t.Errorf("a timed-out call ended with %v and says %q, want DeadlineExceeded saying %q", err, said.Error(), timed.Error())
	}
	silent := &client.Silent{Procedure: serverv1connect.ServerServiceHostingProcedure, Wait: 5 * time.Second}
	err = public(connect.NewError(connect.CodeUnavailable, silent.Error()).WithCause(silent), nil)
	if quiet, ok := errors.AsType[*Silent](err); !ok || quiet.Error() != silent.Error() || connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("a silent stream ended with %v, want Unavailable carrying Silent", err)
	}
	if got := Title(serverv1connect.ServerServicePingProcedure); got != "Server ping" {
		t.Errorf("Title() = %q, want %q", got, "Server ping")
	}
}
