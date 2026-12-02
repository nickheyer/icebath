package hooks

import (
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/turns"
)

// The moments the rooms fire hook points at, told to the hooks so the hooks screen and Doctor say what fires each point
func Register(registry *hooks.Registry) {
	registry.Register(hooks.Sites(turns.Fires))
}
