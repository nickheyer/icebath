package kanban

import (
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/dispatch"
)

// registerHooks registers hook event metadata emitted by the task board and dispatcher.
func registerHooks(registry *hooks.Registry) {
	registry.Register(hooks.Sites(slices.Concat(board.Fires, dispatch.Fires)))
}
