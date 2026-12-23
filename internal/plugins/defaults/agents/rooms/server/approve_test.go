package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	roomsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
)

// TestAnsweringARoomApprovalHoldsAClientNotTheHTTPOwner verifies that /rooms approve and /rooms deny hold a ticketed caller to
// CanApprove, as RoomsService.Approve does, while the profile's owner on the HTTP API (From.API, whose owner ticket carries no CanApprove)
// answers as it answers a run's approval there.
func TestAnsweringARoomApprovalHoldsAClientNotTheHTTPOwner(t *testing.T) {
	v := ownerVerbs(t)
	maple, helper, _ := testSeats()
	status, err := json.Marshal(Told{
		Standing: room.Standing{Asks: 2},
		Asks: []room.Ask{
			{Room: "copy", Member: maple.ID, Task: "dtask:1", Generation: 2, Request: "req-1", Command: "git push",
				Choices: []string{approvals.Once, approvals.Deny}},
			{Room: "copy", Member: helper.ID, Task: "dtask:2", Generation: 1, Request: "req-2", Title: "deploy tag",
				Choices: []string{approvals.Once, approvals.Deny}},
		},
	})
	testFine(t, "marshaling host status", err)
	_, err = v.store.Ingest(t.Context(), room.Pushed{
		Room: "copy", Name: "Release", Members: []room.Member{maple, helper}, Authority: "install:home", Epoch: 1, Latest: 1,
		Events: []room.Event{{Room: "copy", Seq: 1, ID: "system:room-created", Actor: room.Actor{Kind: room.ActorSystem, ID: "room-control"},
			Epoch: 1, Payload: room.Creation{Name: "Release", Members: []string{maple.ID, helper.ID}}, At: testAt}},
		Home: "home", Label: "Home", Profile: "default", Status: string(status),
	})
	testFine(t, "ingesting replica with pending asks", err)

	// A chat sender restricted to the read-only commands carries no ticket, so CanApprove does not hold it; the read-only rule does.
	restricted := ownerFrom
	restricted.Limited, restricted.Chat = true, true
	for _, verb := range []string{"approve", "deny"} {
		if said, _, err := v.Run(t.Context(), restricted, verb+" copy @maple"); err == nil || !strings.Contains(err.Error(), "Only command admins") {
			t.Errorf("/rooms %s from a restricted chat sender = %q, %v, want it refused", verb, said, err)
		}
	}
	if ops, err := v.store.Outbox(t.Context(), "copy"); err != nil || len(ops) != 0 {
		t.Fatalf("replica outbox after a restricted chat sender's answers = %d operations, %v, want none", len(ops), err)
	}

	scoping(t, v.config)("default", func(ctx context.Context) {
		for _, verb := range []string{"approve", "deny"} {
			said, _, err := v.Run(ctx, ownerFrom, verb+" copy @maple")
			if connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "does not allow") {
				t.Errorf("/rooms %s from a client ticket without CanApprove = %q, %v, want PermissionDenied", verb, said, err)
			}
		}
		// RoomsService.Command says the refusal in its own words, not with its code in front.
		told, err := (&service{config: v.config, store: v.store, verbs: v}).Command(ctx, &roomsv1.CommandRequest{Profile: "default",
			Words: "approve copy @maple"})
		if err != nil || told.GetOk() || !strings.HasPrefix(told.GetOutput(), "This connection's ticket does not allow") {
			t.Errorf("RoomsService.Command approve through a client ticket without CanApprove = %v, %v, want the refusal in its own words",
				told, err)
		}
		// The check runs on the request's goroutine, so it reports with Errorf, never Fatalf.
		if ops, err := v.store.Outbox(ctx, "copy"); err != nil || len(ops) != 0 {
			t.Errorf("replica outbox after refused answers = %d operations, %v, want none", len(ops), err)
		}
		owner := ownerFrom
		owner.API = true
		said, ok, err := v.Run(ctx, owner, "approve copy @maple")
		if err != nil || !ok || said != "Queued a one-time approval for maple to run git push. Host Home applies it at the next sync." {
			t.Errorf("/rooms approve from the HTTP API's owner = (ok=%t, %q, %v), want the approval queued", ok, said, err)
		}
		said, ok, err = v.Run(ctx, owner, "deny copy @helpy")
		if err != nil || !ok || said != "Queued a denial for Helen not to run deploy tag. Host Home applies it at the next sync." {
			t.Errorf("/rooms deny from the HTTP API's owner = (ok=%t, %q, %v), want the denial queued", ok, said, err)
		}
	})
}
