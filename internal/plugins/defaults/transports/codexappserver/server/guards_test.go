package server

import (
	"maps"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/codexappserver/v1/codexappserverv1connect"
)

// TestInstallingAndSigningInToCodexAreGuarded verifies that installing the Codex program and signing in to Codex need the capability
// LspService.Install and ProviderService.StartSignIn need, and that reading Codex's state is not guarded (Use holds turning it on itself).
func TestInstallingAndSigningInToCodexAreGuarded(t *testing.T) {
	want := map[string]string{
		codexappserverv1connect.CodexAppServiceInstallProcedure: server.CanLower,
		codexappserverv1connect.CodexAppServiceSignInProcedure:  server.CanLower,
	}
	if got := (&service{}).Guards(); !maps.Equal(got, want) {
		t.Fatalf("Guards() = %v, want %v", got, want)
	}
}
