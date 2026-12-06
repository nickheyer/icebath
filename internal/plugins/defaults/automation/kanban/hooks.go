package kanban

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/dispatch"
)

// The moments the task board and its dispatcher fire hook points at, told to the hooks so the hooks screen and Doctor say what fires each
// point
func registerHooks(registry *hooks.Registry) {
	registry.Register(hooks.Sites(slices.Concat(board.Fires, dispatch.Fires)))
}
