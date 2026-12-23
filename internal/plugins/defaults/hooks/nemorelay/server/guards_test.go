package server

import (
	"maps"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/nemorelay/v1/nemorelayv1connect"
)

// TestOnlyWhatReadsIsOpenToAnAgent verifies that an agent process may read NeMo Relay's state, its changes and the runtime's log, and
// nothing that writes, starts or validates.
func TestOnlyWhatReadsIsOpenToAnAgent(t *testing.T) {
	want := []string{nemorelayv1connect.NemoRelayServiceLogProcedure, nemorelayv1connect.NemoRelayServiceStatusProcedure,
		nemorelayv1connect.NemoRelayServiceWatchProcedure}
	if got := slices.Sorted(slices.Values((&service{}).Reads())); !slices.Equal(got, want) {
		t.Fatalf("Reads() = %v, want %v", got, want)
	}
}

// TestReinstallingTheRelayRuntimeIsGuarded verifies that reinstalling the NeMo Relay runtime, which downloads and runs its programs
// again, needs CanLower, the switch, plugins file and plugin keep being held in their handlers.
func TestReinstallingTheRelayRuntimeIsGuarded(t *testing.T) {
	want := map[string]string{nemorelayv1connect.NemoRelayServiceReinstallProcedure: server.CanLower}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
