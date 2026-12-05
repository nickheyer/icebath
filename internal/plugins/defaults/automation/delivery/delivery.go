package delivery

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/delivery/runner"
)

// Register adds the run result destinations that do not need a chat app: a session's transcript, a notice in the app, a file and a
// comment on a GitHub pull request.
func Register(registries *plugins.Registries) {
	runner.Register(registries.Runner, registries.Terminal.Host())
}
