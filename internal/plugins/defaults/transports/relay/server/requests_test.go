package server

import (
	"os"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	relayv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/relay/v1"
)

// TestClientRequestsActOncePerRequestID verifies that AddClient, RenewClient and RemoveClient sent again with the same request ID get
// the first answer, the key it issued included, and change the clients once, while another request ID and a request with no request ID
// each act again.
func TestClientRequestsActOncePerRequestID(t *testing.T) {
	r, cfg := clientsOf(t)
	if err := os.MkdirAll(cfg.ProfileDir(cfg.Profile()), 0o700); err != nil {
		t.Fatal(err)
	}
	s := &service{config: cfg, relay: r}
	ctx := t.Context()
	profile := cfg.Profile()
	clients := func() int {
		t.Helper()
		listed, err := r.Clients(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return len(listed)
	}
	add := &relayv1.AddClientRequest{Profile: profile, Name: "app-a", RequestId: "add-a"}
	added, err := s.AddClient(ctx, add)
	if err != nil || added.GetKey() == "" {
		t.Fatalf("AddClient with add-a = %v, %v, want a key", added, err)
	}
	if again, err := s.AddClient(ctx, add); err != nil || !proto.Equal(added, again) || clients() != 1 {
		t.Fatalf("AddClient sent again with add-a = %v, %v with %d clients, want the first key and one client", again, err, clients())
	}
	for _, id := range []string{"add-b", ""} {
		if _, err := s.AddClient(ctx, &relayv1.AddClientRequest{Profile: profile, Name: "app-a", RequestId: id}); connect.CodeOf(err) !=
			connect.CodeFailedPrecondition {
			t.Errorf("AddClient with request ID %q for a client that exists = %v, want FailedPrecondition", id, err)
		}
	}

	renew := &relayv1.ClientRequest{Profile: profile, Name: "app-a", RequestId: "renew-a"}
	renewed, err := s.RenewClient(ctx, renew)
	if err != nil || renewed.GetKey() == "" || renewed.GetKey() == added.GetKey() {
		t.Fatalf("RenewClient with renew-a = %v, %v, want a new key", renewed, err)
	}
	again, err := s.RenewClient(ctx, renew)
	if _, works := r.holder(cfg, renewed.GetKey()); err != nil || !proto.Equal(renewed, again) || !works {
		t.Fatalf("RenewClient sent again with renew-a = %v, %v, want the first key, still working (%t)", again, err, works)
	}
	other, err := s.RenewClient(ctx, &relayv1.ClientRequest{Profile: profile, Name: "app-a", RequestId: "renew-b"})
	if _, works := r.holder(cfg, renewed.GetKey()); err != nil || other.GetKey() == renewed.GetKey() || works {
		t.Errorf("RenewClient with renew-b = %v, %v, want another key that turns the one before off (still working: %t)", other, err,
			works)
	}
	bare, err := s.RenewClient(ctx, &relayv1.ClientRequest{Profile: profile, Name: "app-a"})
	if err != nil || bare.GetKey() == other.GetKey() {
		t.Errorf("RenewClient with no request ID = %v, %v, want another key", bare, err)
	}

	remove := &relayv1.ClientRequest{Profile: profile, Name: "APP-A", RequestId: "remove-a"}
	removed, err := s.RemoveClient(ctx, remove)
	if err != nil || clients() != 0 {
		t.Fatalf("RemoveClient with remove-a = %v, %v with %d clients, want none left", removed, err, clients())
	}
	if again, err := s.RemoveClient(ctx, remove); err != nil || !proto.Equal(removed, again) {
		t.Errorf("RemoveClient sent again with remove-a = %v, %v, want the first answer", again, err)
	}
	for _, id := range []string{"remove-b", ""} {
		if _, err := s.RemoveClient(ctx, &relayv1.ClientRequest{Profile: profile, Name: "app-a", RequestId: id}); connect.CodeOf(err) !=
			connect.CodeFailedPrecondition {
			t.Errorf("RemoveClient with request ID %q for a client already gone = %v, want FailedPrecondition", id, err)
		}
	}
}
