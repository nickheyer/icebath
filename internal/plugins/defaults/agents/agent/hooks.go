package agent

import (
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
)

// registerHooks registers the agent's hook firing sites for the hook listings and doctor diagnostics.
func registerHooks(registry *hooks.Registry) {
	registry.Register(hooks.Sites(server.Fires))
}
