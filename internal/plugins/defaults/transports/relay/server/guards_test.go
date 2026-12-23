package server

import (
	"maps"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/relay/v1/relayv1connect"
)

// TestIssuingRelayKeysIsGuarded verifies that issuing a relay client key, issuing it again and changing what a client may do, which let
// another program use the profile's model accounts, need CanLower, and that reading the relay and removing a client do not.
func TestIssuingRelayKeysIsGuarded(t *testing.T) {
	want := map[string]string{
		relayv1connect.RelayServiceAddClientProcedure:    server.CanLower,
		relayv1connect.RelayServiceRenewClientProcedure:  server.CanLower,
		relayv1connect.RelayServiceUpdateClientProcedure: server.CanLower,
	}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
