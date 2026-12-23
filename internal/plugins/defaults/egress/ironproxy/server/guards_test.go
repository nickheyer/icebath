package server

import (
	"maps"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/egress/v1/egressv1connect"
)

// TestTurningTheKeyProxyOffIsGuardedLikeItsSwitch verifies that turning the key proxy on and off, stopping it and restarting it need the
// capability writing its switch through ConfigService.Set needs, and that reading its state, starting it and reloading it do not.
func TestTurningTheKeyProxyOffIsGuardedLikeItsSwitch(t *testing.T) {
	want := map[string]string{
		egressv1connect.EgressServiceTurnProcedure:    server.CanLower,
		egressv1connect.EgressServiceStopProcedure:    server.CanLower,
		egressv1connect.EgressServiceRestartProcedure: server.CanLower,
	}
	guarded, ok := any(&service{}).(server.Guarded)
	if !ok {
		t.Fatal("EgressService guards no procedure, so a client that could not write the key proxy switch can turn the proxy off")
	}
	if got := guarded.Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
