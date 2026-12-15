package client

import (
	"context"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/server"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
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
