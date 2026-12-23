package server

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	mcpv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
)

// TestAcceptingHooksAndAnsweringApprovalsNeedTheirStanding verifies that the two parts of the MCP bridge that act for the user hold the
// caller as the procedures doing the same do: ServeTools with accept_hooks approves every hook, which HooksService.Accept guards with
// CanLower, and permissions_respond answers an approval, which AgentService.Approve guards with CanApprove. A ticket carrying neither is
// refused both, while serving the bridge without accepting hooks stays open to it.
func TestAcceptingHooksAndAnsweringApprovalsNeedTheirStanding(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	ticketed := servertest.Ticketed(t, cfg)
	svc := &service{config: cfg}
	ticketed("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		if _, err := svc.ServeTools(ctx, &mcpv1.ServeToolsRequest{Profile: "default", Tools: true, AcceptHooks: true}); connect.CodeOf(err) !=
			connect.CodePermissionDenied || !strings.Contains(err.Error(), "does not allow") {
			t.Errorf("ServeTools with accept_hooks from a ticket without CanLower = %v, want PermissionDenied", err)
		}
		if _, err := svc.ServeTools(ctx, &mcpv1.ServeToolsRequest{Profile: "default"}); err != nil {
			t.Errorf("ServeTools without accept_hooks = %v, want the bridge served", err)
		}
		said, err := (&bridge{}).run(ctx, "permissions_respond", map[string]any{"id": "approval-1", "decision": "deny"}, true)
		if connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "does not allow") {
			t.Errorf("permissions_respond from a ticket without CanApprove = %q, %v, want PermissionDenied", said, err)
		}
	})
}
