package rooms

import (
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/turns"
)

// Registers hook emission sites used by rooms for the hook listings and doctor.
func registerHooks(registry *hooks.Registry) {
	registry.Register(hooks.Sites(turns.Fires))
}
