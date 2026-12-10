package mcp

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// registerRunner registers the MCP event subscription runner.
func registerRunner(registry *runner.Registry, manager *tools.Manager) {
	registry.Register(manager.Subscribing())
}
