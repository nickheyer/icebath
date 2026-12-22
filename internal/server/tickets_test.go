package server

import (
	"errors"
	"testing"
)

// A host-scoped ticket admits a connection that names any profile this server hosts, while a profile-scoped ticket admits only its own
// profile, and neither admits a profile the server does not host.
func TestAHostTicketServesEveryHostedProfile(t *testing.T) {
	hosted := map[string]bool{"default": true, "work": true}
	tickets, err := NewTickets("instance-a", func(profile string) bool { return hosted[profile] })
	if err != nil {
		t.Fatal(err)
	}
	mint := func(scope string) string {
		t.Helper()
		text, err := tickets.Mint("default", "uid:1000", PurposeInteractive, scope, false, Peer{})
		if err != nil {
			t.Fatal(err)
		}
		return text
	}
	grant, err := tickets.Spend(mint(ScopeHost), "work")
	if err != nil || grant.Profile != "default" || grant.Scope != ScopeHost || !grant.Reaches("work") {
		t.Fatalf("Spend(host ticket, work) = (%+v, %v), want the host grant minted for default", grant, err)
	}
	if _, err := tickets.Spend(mint(ScopeHost), "elsewhere"); !errors.Is(err, ErrTicketBinding) {
		t.Fatalf("Spend(host ticket, unhosted profile) = %v, want ErrTicketBinding", err)
	}
	if _, err := tickets.Spend(mint(ScopeProfile), "work"); !errors.Is(err, ErrTicketBinding) {
		t.Fatalf("Spend(profile ticket for default, work) = %v, want ErrTicketBinding", err)
	}
	for _, profile := range []string{"default", ""} {
		if grant, err := tickets.Spend(mint(ScopeProfile), profile); err != nil || grant.Profile != "default" {
			t.Fatalf("Spend(profile ticket for default, %q) = (%+v, %v), want the grant for default", profile, grant, err)
		}
	}
}

// TestOnlyAPurposeThatAdmitsSomethingIsMinted verifies that the store mints every purpose something reads and refuses the others.
func TestOnlyAPurposeThatAdmitsSomethingIsMinted(t *testing.T) {
	tickets, err := NewTickets("instance-a", func(profile string) bool { return profile == "default" })
	if err != nil {
		t.Fatal(err)
	}
	for _, purpose := range []string{PurposeInteractive, PurposeNativeHTTP, PurposeProfileCreate, PurposeProfileRegistry} {
		if _, err := tickets.Mint("default", "uid:1000", purpose, ScopeProfile, false, Peer{Seated: true}); err != nil {
			t.Errorf("Mint(%s) = %v, want a ticket", purpose, err)
		}
	}
	for _, purpose := range []string{"exposure", "worker-adoption", ""} {
		for _, peer := range []Peer{{}, {Seated: true}, {Agent: true}} {
			if _, err := tickets.Mint("default", "uid:1000", purpose, ScopeProfile, false, peer); !errors.Is(err, ErrTicketBinding) {
				t.Errorf("Mint(%q) for %+v = %v, want ErrTicketBinding", purpose, peer, err)
			}
		}
	}
}
