package agent

import (
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
)

// The moments the agent fires hook points at, told to the hooks so the hooks screen and Doctor say what fires each point
func registerHooks(registry *hooks.Registry) {
	registry.Register(hooks.Sites(server.Fires))
}
