package loops

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/server"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// registerRunner registers the loops scheduler as a background runner service.
func registerRunner(registry *runner.Registry, loops *server.Loops) {
	registry.Register(loops)
}
