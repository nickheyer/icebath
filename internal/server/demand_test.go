package server

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
)

// TestDemandHoldsAHandlerToTheGuardsRules verifies that Demand, which a handler calls for the requests of an unguarded procedure that
// need a capability, applies the rules a guard applies: callers with no ticket pass, an agent process and a ticket without the capability
// are refused, a seated caller passes, and an unproven caller is refused a prompt answer and cannot lower a protection with no window
// open to confirm in, also when the request reached no server.
func TestDemandHoldsAHandlerToTheGuardsRules(t *testing.T) {
	s, _ := serving(t)
	base := context.WithValue(context.Background(), sharingKey{}, s)
	full := slices.Sorted(slices.Values(purposeCapabilities()[PurposeInteractive]))
	with := func(ctx context.Context, grant Grant) context.Context {
		return context.WithValue(ctx, grantKey{}, grant)
	}
	seated := Grant{Profile: "default", Scope: ScopeHost, Purpose: PurposeInteractive, Capabilities: full, Seated: true}
	unseated := Grant{Profile: "default", Scope: ScopeHost, Purpose: PurposeInteractive, Capabilities: full}
	agent := Grant{Profile: "default", Scope: ScopeHost, Purpose: PurposeInteractive, Capabilities: []string{CanRead}, Agent: true}
	web := Grant{Profile: "default", Scope: ScopeProfile, Purpose: PurposeNativeHTTP, Capabilities: []string{"http:owner"}, Seated: true}
	cases := []struct {
		name       string
		ctx        context.Context
		capability string
		refused    string
	}{
		{"no ticket", base, CanLower, ""},
		{"seated", with(base, seated), CanLower, ""},
		{"seated answering", with(base, seated), CanApprove, ""},
		{"a capability no window confirms", with(base, unseated), CanRead, ""},
		{"an agent process", with(base, agent), CanLower, "Processes started by the agent"},
		{"a ticket without the capability", with(base, web), CanLower, "does not allow"},
		{"unproven, no window open", with(base, unseated), CanLower, "No client that answers server requests is connected"},
		{"unproven answering", with(base, unseated), CanApprove, "Answer from a client that answers server requests."},
		{"unproven, no server", with(context.Background(), unseated), CanLower, "lowers a protection"},
	}
	for _, tc := range cases {
		err := Demand(tc.ctx, tc.capability, "/thing on")
		switch {
		case tc.refused == "" && err != nil:
			t.Errorf("%s: Demand = %v, want it to pass", tc.name, err)
		case tc.refused != "" && (connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), tc.refused)):
			t.Errorf("%s: Demand = %v, want PermissionDenied containing %q", tc.name, err, tc.refused)
		}
	}
}

// TestDemandWaitsForTheUsersWordLikeAGuard verifies that an unproven caller's Demand for CanLower waits for /confirm in an attached window
// under the name the handler gave, and passes once confirmed, as a guarded procedure does.
func TestDemandWaitsForTheUsersWordLikeAGuard(t *testing.T) {
	s, _ := serving(t)
	const window = "bbbbbbbbbbbbbbbb"
	leave := s.Windows.Attend(window, false)
	defer leave()
	yes := true
	if _, err := s.Declare(context.WithValue(context.Background(), windowIDKey{}, window), Declaration{ServerRequests: &yes}); err != nil {
		t.Fatal(err)
	}
	full := slices.Sorted(slices.Values(purposeCapabilities()[PurposeInteractive]))
	unseated := Grant{Profile: "default", Scope: ScopeHost, Purpose: PurposeInteractive, Capabilities: full, PID: os.Getpid()}
	ctx, cancel := context.WithCancel(context.WithValue(context.WithValue(context.Background(), sharingKey{}, s), grantKey{}, unseated))
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Demand(ctx, CanLower, "/thing on") }()
	code := ""
	for deadline := time.Now().Add(10 * time.Second); code == "" && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if list := s.Confirming("default"); len(list) > 0 {
			code, _, _ = strings.Cut(list[0], " ")
		}
	}
	if code == "" {
		cancel()
		<-done
		t.Fatal("Demand from an unproven caller with a window attached asked nothing to confirm")
	}
	asked, found := s.Confirm("default", code, true)
	if !found || !strings.Contains(asked, "/thing on") {
		t.Fatalf("Confirm = %q, %v, want the request named /thing on", asked, found)
	}
	if err := <-done; err != nil {
		t.Fatalf("Demand after the user confirmed = %v, want nil", err)
	}
}
