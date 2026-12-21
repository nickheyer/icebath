package server

import (
	"maps"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/nemorelay/v1/nemorelayv1connect"
)

// TestReinstallingTheRelayRuntimeIsGuarded verifies that reinstalling the NeMo Relay runtime, which downloads and runs its programs
// again, needs CanLower, the switch, plugins file and plugin keep being held in their handlers.
func TestReinstallingTheRelayRuntimeIsGuarded(t *testing.T) {
	want := map[string]string{nemorelayv1connect.NemoRelayServiceReinstallProcedure: server.CanLower}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
