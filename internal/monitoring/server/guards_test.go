package server

import (
	"maps"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/monitoring/v1/monitoringv1connect"
)

// TestMakingAMetricsTokenIsGuarded verifies that making a /metrics token, which saves a new key to the server's metrics and hands it to
// the caller, needs CanLower, and that reading the monitoring state does not.
func TestMakingAMetricsTokenIsGuarded(t *testing.T) {
	want := map[string]string{monitoringv1connect.MonitoringServiceTokenProcedure: server.CanLower}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
