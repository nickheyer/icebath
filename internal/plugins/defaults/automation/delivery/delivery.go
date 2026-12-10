package delivery

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/delivery/runner"
)

// Register adds built-in result delivery targets (session transcript, app notice, file, webhook, and GitHub PR comment).
func Register(registries *plugins.Registries) {
	runner.Register(registries.Runner, registries.Terminal.Host())
}
