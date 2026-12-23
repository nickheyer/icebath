package server

import (
	"context"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	accessv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/gateway/access/v1"
)

// TestApproveActsOncePerRequestID verifies that Approve sent again with the same request ID gets the first answer and greets the
// approved sender once, that another request ID runs the approval again and finds the pairing request used up, and that a request with
// no request ID approves another sender and finds its own pairing request used up when sent again.
func TestApproveActsOncePerRequestID(t *testing.T) {
	s, cfg := setup(t)
	ctx := t.Context()
	if err := cfg.Set(accessconfig.Of(gatewayconfig.Platform("telegram"), accessconfig.DirectPolicy), accessconfig.Pairing); err != nil {
		t.Fatal(err)
	}
	for _, user := range []string{"1", "2"} {
		if got := s.access.Admit(ctx, cfg, access.Request{Platform: "telegram", Chat: user, Kind: access.Direct, User: user,
			Name: "Stranger " + user}); got.Verdict != access.Pair {
			t.Fatalf("admit verdict for %s = %+v, want Pair", user, got)
		}
	}
	// Only the greetings of approved senders reach the chat app from here on.
	var greeted []string
	s.access.Answering(func(_ context.Context, _ *config.Config, platform, address, _ string) error {
		greeted = append(greeted, platform+":"+address)
		return nil
	})
	listed, err := s.List(ctx, &accessv1.ListRequest{})
	if err != nil || len(listed.GetPending()) != 2 {
		t.Fatalf("pending pairing requests = %+v, %v, want two", listed.GetPending(), err)
	}
	first, second := listed.GetPending()[0], listed.GetPending()[1]
	asked := &accessv1.ApproveRequest{Platform: first.GetPlatform(), Id: first.GetId(), RequestId: "approve-a"}
	approved, err := s.Approve(ctx, asked)
	if err != nil || approved.GetPerson().GetUser() != first.GetUser() {
		t.Fatalf("approving %s = %+v, %v", first.GetUser(), approved, err)
	}
	again, err := s.Approve(ctx, asked)
	if err != nil || !proto.Equal(approved, again) || len(greeted) != 1 {
		t.Fatalf("Approve sent again with approve-a = %+v, %v after %d greetings, want the first answer and one greeting", again, err,
			len(greeted))
	}
	other := &accessv1.ApproveRequest{Platform: first.GetPlatform(), Id: first.GetId(), RequestId: "approve-b"}
	if _, err := s.Approve(ctx, other); connect.CodeOf(err) != connect.CodeInvalidArgument || len(greeted) != 1 {
		t.Errorf("Approve with approve-b for a used pairing request = %v after %d greetings, want InvalidArgument and no greeting", err,
			len(greeted))
	}
	bare := &accessv1.ApproveRequest{Platform: second.GetPlatform(), Id: second.GetId()}
	if done, err := s.Approve(ctx, bare); err != nil || done.GetPerson().GetUser() != second.GetUser() || len(greeted) != 2 {
		t.Fatalf("approving %s with no request ID = %+v, %v after %d greetings, want it approved and greeted", second.GetUser(), done, err,
			len(greeted))
	}
	if _, err := s.Approve(ctx, bare); connect.CodeOf(err) != connect.CodeInvalidArgument || len(greeted) != 2 {
		t.Errorf("Approve sent again with no request ID = %v after %d greetings, want InvalidArgument and no greeting", err, len(greeted))
	}
}
