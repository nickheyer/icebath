package server

import (
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	accessv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/gateway/access/v1"
)

// TestAccessChangesActOncePerRequestID verifies that Deny, Add, Revoke, Block, Unblock and Clear sent again with the request ID of an
// earlier request get that request's answer and change nothing more, also after what the first one changed was put back, and that
// another request ID, and none, act again.
func TestAccessChangesActOncePerRequestID(t *testing.T) {
	s, cfg := setup(t)
	ctx := t.Context()
	if err := cfg.Set(accessconfig.Of(gatewayconfig.Platform("telegram"), accessconfig.DirectPolicy), accessconfig.Pairing); err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// refused fails the test unless err says the request ran again and found nothing left to change.
	refused := func(what string, err error) {
		t.Helper()
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s = %v, want InvalidArgument", what, err)
		}
	}
	listed := func() *accessv1.ListResponse {
		t.Helper()
		listed, err := s.List(ctx, &accessv1.ListRequest{})
		must(err)
		return listed
	}
	// asking makes user ask to pair over telegram and returns the ID of the pairing request.
	asking := func(user string) string {
		t.Helper()
		if got := s.access.Admit(ctx, cfg, access.Request{Platform: "telegram", Chat: user, Kind: access.Direct, User: user,
			Name: "Stranger " + user}); got.Verdict != access.Pair {
			t.Fatalf("admit verdict for %s = %+v, want Pair", user, got)
		}
		for _, pending := range listed().GetPending() {
			if pending.GetUser() == user {
				return pending.GetId()
			}
		}
		t.Fatalf("no pairing request of %s is pending", user)
		return ""
	}
	// approved reports whether user was approved by hand, and blocked whether user is blocked.
	approved := func(user string) bool {
		t.Helper()
		for _, p := range listed().GetApproved() {
			if p.GetUser() == user && p.GetOrigin() == accessv1.Origin_ORIGIN_APPROVED {
				return true
			}
		}
		return false
	}
	blocked := func(user string) bool {
		t.Helper()
		for _, p := range listed().GetBlocked() {
			if p.GetUser() == user {
				return true
			}
		}
		return false
	}
	who := func(user, id string) *accessv1.PersonRequest {
		return &accessv1.PersonRequest{Platform: "telegram", User: user, Name: "Person " + user, RequestId: id}
	}

	first, second := asking("1"), asking("2")
	deny := func(pending, id string) (*accessv1.DenyResponse, error) {
		return s.Deny(ctx, &accessv1.DenyRequest{Platform: "telegram", Id: pending, RequestId: id})
	}
	denied, err := deny(first, "deny-a")
	must(err)
	if again, err := deny(first, "deny-a"); err != nil || !proto.Equal(again, denied) {
		t.Fatalf("Deny sent again with deny-a = %v, %v, want the first answer %v", again, err, denied)
	}
	_, err = deny(first, "deny-b")
	refused("Deny of a dismissed pairing request with deny-b", err)
	_, err = deny(second, "")
	must(err)
	_, err = deny(second, "")
	refused("Deny sent again with no request ID", err)

	add := func(id string) *accessv1.PersonResponse {
		t.Helper()
		added, err := s.Add(ctx, who("7", id))
		must(err)
		return added
	}
	revoke := func(user, id string) (*accessv1.RevokeResponse, error) {
		return s.Revoke(ctx, who(user, id))
	}
	added := add("add-a")
	_, err = revoke("7", "")
	must(err)
	if again := add("add-a"); !proto.Equal(again, added) || approved("7") {
		t.Fatalf("Add sent again with add-a = %v with the user approved %v, want the first answer and the user left revoked", again,
			approved("7"))
	}
	for _, id := range []string{"add-b", ""} {
		add(id)
		if !approved("7") {
			t.Fatalf("Add with request ID %q left the user unapproved, want it run again", id)
		}
		_, err := revoke("7", "")
		must(err)
	}

	_, err = s.Add(ctx, who("8", ""))
	must(err)
	revoked, err := revoke("8", "revoke-a")
	must(err)
	if again, err := revoke("8", "revoke-a"); err != nil || !proto.Equal(again, revoked) {
		t.Fatalf("Revoke sent again with revoke-a = %v, %v, want the first answer %v", again, err, revoked)
	}
	for _, id := range []string{"revoke-b", ""} {
		_, err := revoke("8", id)
		refused("Revoke of a revoked user with request ID "+id, err)
	}

	block := func(id string) *accessv1.PersonResponse {
		t.Helper()
		done, err := s.Block(ctx, who("9", id))
		must(err)
		return done
	}
	unblock := func(id string) (*accessv1.PersonResponse, error) {
		return s.Unblock(ctx, who("9", id))
	}
	held := block("block-a")
	_, err = unblock("")
	must(err)
	if again := block("block-a"); !proto.Equal(again, held) || blocked("9") {
		t.Fatalf("Block sent again with block-a = %v with the user blocked %v, want the first answer and the user left unblocked", again,
			blocked("9"))
	}
	for _, id := range []string{"block-b", ""} {
		block(id)
		if !blocked("9") {
			t.Fatalf("Block with request ID %q left the user unblocked, want it run again", id)
		}
		_, err := unblock("")
		must(err)
	}
	block("")
	unblocked, err := unblock("unblock-a")
	must(err)
	if again, err := unblock("unblock-a"); err != nil || !proto.Equal(again, unblocked) {
		t.Fatalf("Unblock sent again with unblock-a = %v, %v, want the first answer %v", again, err, unblocked)
	}
	for _, id := range []string{"unblock-b", ""} {
		_, err := unblock(id)
		refused("Unblock of an unblocked user with request ID "+id, err)
	}

	clearing := func(id string) *accessv1.ClearResponse {
		t.Helper()
		done, err := s.Clear(ctx, &accessv1.ClearRequest{Platform: "telegram", RequestId: id})
		must(err)
		return done
	}
	asking("3")
	cleared := clearing("clear-a")
	if cleared.GetCleared() != 1 {
		t.Fatalf("Clear with clear-a = %v, want one pairing request cleared", cleared)
	}
	asking("4")
	if again := clearing("clear-a"); !proto.Equal(again, cleared) || len(listed().GetPending()) != 1 {
		t.Fatalf("Clear sent again with clear-a = %v with %d pairing requests left, want the first answer and the new request kept",
			again, len(listed().GetPending()))
	}
	if other := clearing("clear-b"); other.GetCleared() != 1 {
		t.Errorf("Clear with clear-b = %v, want the new pairing request cleared", other)
	}
	if bare := clearing(""); bare.GetCleared() != 0 {
		t.Errorf("Clear with no request ID = %v, want it run again and clear nothing", bare)
	}
}
