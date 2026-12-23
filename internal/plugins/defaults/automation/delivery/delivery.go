package delivery

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/delivery/runner"
)

// Register adds built-in result delivery targets (session note, notice to the profile's clients, file, webhook, and GitHub pull request
// comment).
func Register(registries *plugins.Registries) {
	runner.Register(registries.Runner, registries.Terminal.Host())
}
