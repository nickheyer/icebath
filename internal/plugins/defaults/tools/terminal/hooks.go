package terminal

import (
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/terminal/tools"
)

// The moments the terminal tool fires hook points at, told to the hooks so the hooks screen and Doctor say what fires each point
func registerHooks(registry *hooks.Registry) {
	registry.Register(hooks.Sites(tools.Fires))
}
