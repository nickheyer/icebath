package server

import (
	"maps"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/relay/v1/relayv1connect"
)

// TestIssuingRelayKeysIsGuarded verifies that issuing a relay client key, and issuing it again, which let another program use the
// profile's model accounts, need CanLower, and that reading the relay and removing a client do not.
func TestIssuingRelayKeysIsGuarded(t *testing.T) {
	want := map[string]string{
		relayv1connect.RelayServiceAddClientProcedure:   server.CanLower,
		relayv1connect.RelayServiceRenewClientProcedure: server.CanLower,
	}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
