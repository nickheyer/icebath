package server

import (
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	roomsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
)

// queuedOps returns how many operations of kind the outbox of the copied room id holds.
func queuedOps(t *testing.T, v *Verbs, id, kind string) int {
	t.Helper()
	ops, err := v.store.Outbox(t.Context(), id)
	testFine(t, "reading the outbox of "+id, err)
	n := 0
	for _, op := range ops {
		if op.Op == kind {
			n++
		}
	}
	return n
}

// TestRoomRequestsActOncePerRequestID verifies that Continue, Retry, Discard, Approve and Command, sent again with the same request ID,
// get the first answer and queue their change for the host of a copied room once, while another request ID and a request with no
// request ID each queue it again.
func TestRoomRequestsActOncePerRequestID(t *testing.T) {
	v := ownerVerbs(t)
	ownerCopy(t, v, "copy", "Release")
	s := &service{config: v.config, store: v.store, verbs: v}
	ctx := t.Context()
	profile := ownerFrom.Profile
	maple, _, _ := testSeats()
	for _, c := range []struct {
		name, kind string
		send       func(id string) (proto.Message, error)
	}{
		{"Continue", room.OpContinue, func(id string) (proto.Message, error) {
			return s.Continue(ctx, &roomsv1.ContinueRequest{Profile: profile, Room: "copy", RequestId: id})
		}},
		{"Retry", room.OpRetry, func(id string) (proto.Message, error) {
			return s.Retry(ctx, &roomsv1.RetryRequest{Profile: profile, Room: "copy", Task: "dtask:1", RequestId: id})
		}},
		{"Discard", room.OpDiscard, func(id string) (proto.Message, error) {
			return s.Discard(ctx, &roomsv1.DiscardRequest{Profile: profile, Room: "copy", Task: "dtask:1", Generation: 2, RequestId: id})
		}},
		{"Approve", room.OpApprove, func(id string) (proto.Message, error) {
			return s.Approve(ctx, &roomsv1.ApproveRequest{Profile: profile, Room: "copy", Member: maple.ID, Task: "dtask:1", Generation: 2,
				Request: "req-1", Choice: "once", RequestId: id})
		}},
		{"Command", room.OpContinue, func(id string) (proto.Message, error) {
			return s.Command(ctx, &roomsv1.CommandRequest{Profile: profile, Words: "continue copy", RequestId: id})
		}},
	} {
		before := queuedOps(t, v, "copy", c.kind)
		first, err := c.send("request-a")
		testFine(t, c.name+" with request-a", err)
		again, err := c.send("request-a")
		testFine(t, c.name+" sent again with request-a", err)
		if queued := queuedOps(t, v, "copy", c.kind) - before; !proto.Equal(first, again) || queued != 1 {
			t.Errorf("%s sent twice with request-a = %v then %v, %d changes queued, want the first answer twice and one change", c.name,
				first, again, queued)
		}
		if _, err := c.send("request-b"); err != nil || queuedOps(t, v, "copy", c.kind)-before != 2 {
			t.Errorf("%s with request-b = %v, %d changes queued, want a second change", c.name, err, queuedOps(t, v, "copy", c.kind)-before)
		}
		if _, err := c.send(""); err != nil || queuedOps(t, v, "copy", c.kind)-before != 3 {
			t.Errorf("%s with no request ID = %v, %d changes queued, want a third change", c.name, err,
				queuedOps(t, v, "copy", c.kind)-before)
		}
	}
}

// TestChangesForACopiedRoomQueueOncePerClientID verifies that a message, a rename and a stop sent again to a copied room with the same
// client-made ID answer as the first time and leave one change in the outbox for the host, while another ID queues another change.
func TestChangesForACopiedRoomQueueOncePerClientID(t *testing.T) {
	v := ownerVerbs(t)
	ownerCopy(t, v, "copy", "Release")
	s := &service{config: v.config, store: v.store, verbs: v}
	ctx := t.Context()
	profile := ownerFrom.Profile
	for _, c := range []struct {
		name, kind string
		send       func(id string) (proto.Message, error)
	}{
		{"Send", room.OpSend, func(id string) (proto.Message, error) {
			return s.Send(ctx, &roomsv1.SendRequest{Profile: profile, Room: "copy", Text: "Ship it.", Id: id})
		}},
		{"Rename", room.OpRename, func(id string) (proto.Message, error) {
			return s.Rename(ctx, &roomsv1.RenameRequest{Profile: profile, Room: "copy", Name: "Launch", Id: id})
		}},
		{"Stop", room.OpStop, func(id string) (proto.Message, error) {
			return s.Stop(ctx, &roomsv1.StopRequest{Profile: profile, Room: "copy", Id: id})
		}},
	} {
		first, err := c.send("change-a")
		testFine(t, c.name+" with change-a", err)
		again, err := c.send("change-a")
		testFine(t, c.name+" sent again with change-a", err)
		if queued := queuedOps(t, v, "copy", c.kind); !proto.Equal(first, again) || queued != 1 {
			t.Errorf("%s sent twice with change-a = %v then %v, %d changes queued, want the same answer and one change", c.name, first,
				again, queued)
		}
		if _, err := c.send("change-b"); err != nil || queuedOps(t, v, "copy", c.kind) != 2 {
			t.Errorf("%s with change-b = %v, %d changes queued, want a second change", c.name, err, queuedOps(t, v, "copy", c.kind))
		}
	}
}

// TestPromoteActsOncePerRequestID verifies that Promote sent again with the same request ID gets the first answer once the copied room
// was taken over, while another request ID and a request with no request ID run the takeover again and find no copy left to take over.
func TestPromoteActsOncePerRequestID(t *testing.T) {
	v := ownerVerbs(t)
	ownerCopy(t, v, "shared", "Shared")
	s := &service{config: v.config, store: v.store, verbs: v}
	ctx := t.Context()
	asked := &roomsv1.PromoteRequest{Profile: ownerFrom.Profile, Room: "shared", RequestId: "promote-a"}
	first, err := s.Promote(ctx, asked)
	testFine(t, "promoting the copied room", err)
	if first.GetEpoch() != 2 || first.GetPrevious() != "install:home" {
		t.Fatalf("the takeover = %v, want epoch 2 after install:home", first)
	}
	again, err := s.Promote(ctx, asked)
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("Promote sent again with promote-a = %v, %v, want the first answer %v", again, err, first)
	}
	for _, id := range []string{"promote-b", ""} {
		_, err := s.Promote(ctx, &roomsv1.PromoteRequest{Profile: ownerFrom.Profile, Room: "shared", RequestId: id})
		if connect.CodeOf(err) != connect.CodeNotFound {
			t.Errorf("Promote with request ID %q after the takeover = %v, want NotFound for a room with no copy left", id, err)
		}
	}
}

// TestUnshareActsOncePerRequestID verifies that Unshare sent again with the same request ID gets the first answer after the peer's sync
// removed the share, while another request ID and a request with no request ID run again and find no share left to end.
func TestUnshareActsOncePerRequestID(t *testing.T) {
	v := ownerVerbs(t)
	made := ownerMade(t, v, "shared", "Shared")
	s := &service{config: v.config, store: v.store, verbs: v}
	ctx := t.Context()
	_, err := v.store.Share(ctx, made.Binding(), ownerFrom.Profile, "peer")
	testFine(t, "sharing the room with a peer", err)
	unshare := func(id string) (*roomsv1.UnshareResponse, error) {
		return s.Unshare(ctx, &roomsv1.UnshareRequest{Profile: ownerFrom.Profile, Room: made.ID, Peer: "peer", RequestId: id})
	}
	first, err := unshare("unshare-a")
	testFine(t, "ending the share", err)
	if !first.GetShare().GetRemoving() {
		t.Fatalf("the ended share = %v, want it marked for removal", first.GetShare())
	}
	// The peer's sync confirms the share ended, which deletes it.
	testFine(t, "deleting the ended share", v.store.Unshared(ctx, made.ID, ownerFrom.Profile, "peer"))
	again, err := unshare("unshare-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("Unshare sent again with unshare-a = %v, %v, want the first answer %v", again, err, first)
	}
	for _, id := range []string{"unshare-b", ""} {
		if _, err := unshare(id); connect.CodeOf(err) != connect.CodeNotFound {
			t.Errorf("Unshare with request ID %q after the share was deleted = %v, want NotFound", id, err)
		}
	}
}
