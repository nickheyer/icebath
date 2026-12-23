package server

import (
	"maps"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/lsp/v1/lspv1connect"
)

// TestTurningALanguageServerOnIsGuardedLikeItsSwitch verifies that turning a language server on or off needs the capability writing its
// switch through ConfigService.Set needs, beside trusting, adding and installing, and that reading, stopping and removing do not.
func TestTurningALanguageServerOnIsGuardedLikeItsSwitch(t *testing.T) {
	want := map[string]string{
		lspv1connect.LspServiceTrustProcedure:   server.CanLower,
		lspv1connect.LspServiceAddProcedure:     server.CanLower,
		lspv1connect.LspServiceInstallProcedure: server.CanLower,
		lspv1connect.LspServiceTurnProcedure:    server.CanLower,
	}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
