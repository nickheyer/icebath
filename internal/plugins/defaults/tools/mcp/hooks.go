package mcp

import (
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
)

// registerHooks registers MCP hook emission sites for inspection by hooks UI and doctor.
func registerHooks(registry *hooks.Registry) {
	registry.Register(hooks.Sites(tools.Fires))
}
