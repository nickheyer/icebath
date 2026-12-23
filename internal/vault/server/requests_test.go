package server

import (
	"testing"

	"google.golang.org/protobuf/proto"

	vaultv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/vault/v1"
)

// sentOnce verifies that a request sent twice with the same request ID takes effect once and gets the first answer the second time, and
// that the same request with another request ID, and with none, takes effect again. undo puts back what a request that took effect
// changed, so every request that runs takes effect again and one answered from its receipt leaves what undo put back. effects counts
// what the requests did, or tells whether the change they make is in place.
func sentOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error), effects func() int, undo func()) {
	t.Helper()
	before := effects()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	if effects() == before {
		t.Fatalf("%s: the first request took no effect", what)
	}
	undo()
	held := effects()
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	if effects() != held {
		t.Fatalf("%s: the request sent again with its request ID took effect again", what)
	}
	for _, id := range []string{"request-b", ""} {
		held := effects()
		if _, err := send(id); err != nil {
			t.Fatalf("%s: the request with request ID %q = %v, want it run again", what, id, err)
		}
		if effects() == held {
			t.Fatalf("%s: the request with request ID %q took no effect, want it run again", what, id)
		}
		undo()
	}
}

// answeredOnce verifies that a request sent twice with the same request ID gets the first answer the second time, and that the same
// request with another request ID, and with none, runs again and is answered for what the first one left.
func answeredOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error)) {
	t.Helper()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	for _, id := range []string{"request-b", ""} {
		if answer, err := send(id); err == nil && proto.Equal(answer, first) {
			t.Errorf("%s: the request with request ID %q answered %v as the first one did, want it run again", what, id, answer)
		}
	}
}

// TestItemChangesAnswerARepeatOnce verifies that Add sent again with the same request ID saves one item and gets the first answer, that
// Remove sent again with the same request ID gets the first answer, the item it removed, and that the same requests with another request
// ID, and with none, run again: Add saves another item, and Remove finds nothing left to remove.
func TestItemChangesAnswerARepeatOnce(t *testing.T) {
	verbs, cfg := vaulted(t)
	s := &service{verbs: verbs}
	ctx := t.Context()
	items := func() int {
		t.Helper()
		listed, err := verbs.List(ctx, cfg, true)
		if err != nil {
			t.Fatal(err)
		}
		return len(listed.GetItems())
	}
	sentOnce(t, "Add", func(id string) (*vaultv1.AddResponse, error) {
		return s.Add(ctx, &vaultv1.AddRequest{Kind: "address", Label: "Home", Origin: "https://shop.example.com", Values: home,
			RequestId: id})
	}, items, func() {})
	login := map[string]string{"identifier_type": "username", "identifier": "me", "password": "a-password-never-shown"}
	added, err := verbs.Add(cfg, "login", "GitHub", "https://github.com", login)
	if err != nil {
		t.Fatal(err)
	}
	handle := added.GetItem().GetHandle()
	answeredOnce(t, "Remove", func(id string) (*vaultv1.RemoveResponse, error) {
		return s.Remove(ctx, &vaultv1.RemoveRequest{Handle: handle, RequestId: id})
	})
}
