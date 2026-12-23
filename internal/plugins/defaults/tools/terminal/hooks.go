package terminal

import (
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/terminal/tools"
)

// Registers hook sites fired by the terminal tool so hooks UI and Doctor can inspect them
func registerHooks(registry *hooks.Registry) {
	registry.Register(hooks.Sites(tools.Fires))
}
