package rooms

import (
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/turns"
)

// Registers hook emission sites used by rooms for inspection in the hooks screen and doctor.
func registerHooks(registry *hooks.Registry) {
	registry.Register(hooks.Sites(turns.Fires))
}
