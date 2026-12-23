package server

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
)

// TestWhatRunsOrSignsInToAToolServerIsGuarded verifies that probing a tool server, which runs the command of the settings it names, and
// signing in to one, which saves the tokens it gets, need the capability saving a server and its credentials needs, and that reading,
// removing, signing out and cancelling do not.
func TestWhatRunsOrSignsInToAToolServerIsGuarded(t *testing.T) {
	guards := (&service{}).Guards()
	for _, procedure := range []string{
		mcpv1connect.McpServiceSaveProcedure,
		mcpv1connect.McpServiceEnableProcedure,
		mcpv1connect.McpServiceInstallConfigProcedure,
		mcpv1connect.McpServiceGitInstallProcedure,
		mcpv1connect.McpServiceSaveBearerProcedure,
		mcpv1connect.McpServiceSaveKeyProcedure,
		mcpv1connect.McpServiceSetValueProcedure,
		mcpv1connect.McpServiceSetFilterProcedure,
		mcpv1connect.McpServiceProbeProcedure,
		mcpv1connect.McpServiceLoginProcedure,
	} {
		if guards[procedure] != server.CanLower {
			t.Errorf("Guards()[%s] = %q, want %q", procedure, guards[procedure], server.CanLower)
		}
	}
	for _, procedure := range []string{
		mcpv1connect.McpServiceListProcedure,
		mcpv1connect.McpServiceGetProcedure,
		mcpv1connect.McpServiceRemoveProcedure,
		mcpv1connect.McpServiceLogoutProcedure,
		mcpv1connect.McpServiceCancelLoginProcedure,
	} {
		if capability, guarded := guards[procedure]; guarded {
			t.Errorf("Guards()[%s] = %q, want it unguarded", procedure, capability)
		}
	}
}
