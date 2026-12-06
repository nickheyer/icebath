package mcp

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// The event subscriptions of MCP servers take what the servers deliver to their routes, start the run of each occurrence through the
// routes' keeper, hear how each run went, and tell of a subscription that ended or paused
func registerRunner(registry *runner.Registry, manager *tools.Manager) {
	registry.Register(manager.Subscribing())
}
