package mcp

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// registerRunner registers the MCP event subscription runner.
func registerRunner(registry *runner.Registry, manager *tools.Servers) {
	registry.Register(manager.Subscribing())
}
