package webhooks

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/server"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// The webhooks start the runs of the events services post, take the listener of this computer while the server runs and keep the inbox
// of the profiles this icebath runs, closed as icebath stops
func registerRunner(registry *runner.Registry, hooks *server.Service) {
	registry.Register(hooks)
}
