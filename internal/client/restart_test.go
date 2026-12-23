package client

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
)

// TestRestartedResendClosesItsTransportOnClose verifies that a session open sent again keeps its new connection for the call and closes
// it with the call.
func TestRestartedResendClosesItsTransportOnClose(t *testing.T) {
	dir, _, _ := hostedTestServer(t, &testRPC{})

	pingSpec := connect.Spec{
		StreamType: connect.StreamTypeUnary,
		Schema:     serverv1.File_icebath_server_v1_server_proto.Services().ByName("ServerService").Methods().ByName("Ping"),
		Procedure:  serverv1connect.ServerServicePingProcedure,
	}
	r := &restarted{
		bounds:  &bounds{id: NewIdentity("default"), served: &served{dir: dir, instance: "previous-instance"}},
		ctx:     t.Context(),
		spec:    pingSpec,
		request: &serverv1.PingRequest{},
		closed:  true,
	}

	var reply serverv1.PingResponse
	if err := r.resend(limited(t), &reply); err != nil {
		t.Fatalf("resend failed: %v", err)
	}
	captured := r.transport
	if captured == nil {
		t.Fatal("resend did not keep the ticketed transport it dialed")
	}

	captured.mu.Lock()
	liveBefore := len(captured.live)
	captured.mu.Unlock()
	if liveBefore == 0 {
		t.Fatal("expected open connection on resent transport before Close")
	}

	if err := r.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	captured.mu.Lock()
	liveAfter := len(captured.live)
	openAfter := len(captured.open)
	captured.mu.Unlock()
	if liveAfter != 0 || openAfter != 0 {
		t.Fatalf("resent transport still holds connections after Close: live=%d open=%d", liveAfter, openAfter)
	}
}

// TestRestartedReceiveDoesNotReplayWithoutRequestID verifies Receive returns the lost-connection error without replaying when a
// mutating session open omits request_id, while the same open with a request id waits for the restarting server and says once that it
// waits.
func TestRestartedReceiveDoesNotReplayWithoutRequestID(t *testing.T) {
	dir, _, host := hostedTestServer(t, &testRPC{})
	// The folder's host stops hosting and answers draining, so a session open that may be sent again waits for its successor.
	host.Leave()

	opened := func(ctx context.Context, request *sessionsv1.CreateRequest, told *atomic.Int32) *restarted {
		id := NewIdentity("default")
		id.Restarting(func() { told.Add(1) })
		return &restarted{
			bounds: &bounds{id: id, served: &served{dir: dir, instance: "previous-instance"}},
			ctx:    ctx,
			spec: connect.Spec{
				StreamType: connect.StreamTypeUnary,
				Procedure:  sessionsv1connect.SessionServiceCreateProcedure,
			},
			failed:  connect.NewError(connect.CodeUnavailable, "server restarting"),
			request: request,
			closed:  true,
		}
	}

	var told atomic.Int32
	r := opened(t.Context(), &sessionsv1.CreateRequest{}, &told)
	lostErr := r.failed
	var reply sessionsv1.CreateResponse
	err := r.Receive(&reply)
	if !errors.Is(err, lostErr) {
		t.Fatalf("Receive returned %v, want %v", err, lostErr)
	}
	if told.Load() != 0 || r.transport != nil {
		t.Fatalf("Receive waited for a restart (%d notices) or dialed again (%v) for a request without request_id", told.Load(),
			r.transport != nil)
	}

	// The caller stops waiting 2*restartLook after the open said it waits, so a slow first look never ends the wait early. In that time
	// the open looks at the folder again and says it waits only once.
	waiting, stop := context.WithTimeout(t.Context(), awaited)
	defer stop()
	var keyedTold atomic.Int32
	r = opened(waiting, &sessionsv1.CreateRequest{RequestId: "request-a"}, &keyedTold)
	r.bounds.id.Restarting(func() {
		keyedTold.Add(1)
		time.AfterFunc(2*restartLook, stop)
	})
	if err := r.Receive(&reply); connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("Receive with a request id while the server restarts = %v (code %v), want CodeCanceled once the caller stops waiting",
			err, connect.CodeOf(err))
	}
	if keyedTold.Load() != 1 {
		t.Fatalf("the open said %d times that it waits for the restart, want 1", keyedTold.Load())
	}
}
