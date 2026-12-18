package client

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/server"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
)

func TestRestartedResendClosesItsTransportOnClose(t *testing.T) {
	dir, _, _ := hostedTestServer(t, &testRPC{})

	var captured *ticketed
	orig := dialLocal
	dialLocal = func(ctx context.Context, d string, window *Window) (*connect.Client, server.Identity, *ticketed, error) {
		conn, id, tr, err := orig(ctx, d, window)
		if err == nil {
			captured = tr
		}
		return conn, id, tr, err
	}
	t.Cleanup(func() { dialLocal = orig })

	pingSpec := connect.Spec{
		StreamType: connect.StreamTypeUnary,
		Schema:     serverv1.File_icebath_server_v1_server_proto.Services().ByName("ServerService").Methods().ByName("Ping"),
		Procedure:  serverv1connect.ServerServicePingProcedure,
	}
	r := &restarted{
		bounds:  &bounds{window: NewWindow("default"), served: &served{dir: dir, instance: "previous-instance"}},
		ctx:     t.Context(),
		spec:    pingSpec,
		request: &serverv1.PingRequest{},
		closed:  true,
	}

	var reply serverv1.PingResponse
	if err := r.resend(t.Context(), &reply); err != nil {
		t.Fatalf("resend failed: %v", err)
	}
	if captured == nil {
		t.Fatal("resend did not dial a ticketed transport")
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
// mutating session open omits request_id.
func TestRestartedReceiveDoesNotReplayWithoutRequestID(t *testing.T) {
	dir, _, _ := hostedTestServer(t, &testRPC{})

	dialedCount := 0
	orig := dialLocal
	dialLocal = func(ctx context.Context, d string, window *Window) (*connect.Client, server.Identity, *ticketed, error) {
		dialedCount++
		return orig(ctx, d, window)
	}
	t.Cleanup(func() { dialLocal = orig })

	lostErr := connect.NewError(connect.CodeUnavailable, "server restarting")
	r := &restarted{
		bounds: &bounds{window: NewWindow("default"), served: &served{dir: dir, instance: "previous-instance"}},
		ctx:    t.Context(),
		spec: connect.Spec{
			StreamType: connect.StreamTypeUnary,
			Procedure:  sessionsv1connect.SessionServiceCreateProcedure,
		},
		failed:  lostErr,
		request: &sessionsv1.CreateRequest{},
		closed:  true,
	}

	var reply sessionsv1.CreateResponse
	err := r.Receive(&reply)
	if !errors.Is(err, lostErr) {
		t.Fatalf("Receive returned %v, want %v", err, lostErr)
	}
	if dialedCount != 0 {
		t.Fatalf("Receive replayed a request without request_id (%d dial attempts)", dialedCount)
	}
}
