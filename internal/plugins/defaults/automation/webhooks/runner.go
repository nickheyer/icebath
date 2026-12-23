package webhooks

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/server"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// registerRunner registers the webhooks service with the runner host.
func registerRunner(registry *runner.Registry, hooks *server.Service) {
	registry.Register(hooks)
}
