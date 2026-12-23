package server

import (
	"maps"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/camofox/v1/camofoxv1connect"
)

// TestSettingCamofoxUpIsGuarded verifies that setting Camofox up, which saves where the agent's browsing goes and the key sent there,
// needs CanLower, and that reading its state does not.
func TestSettingCamofoxUpIsGuarded(t *testing.T) {
	want := map[string]string{camofoxv1connect.CamofoxServiceSetupProcedure: server.CanLower}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
