package batch

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/server"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// registerRunner registers Batches as a runner source and background service so interrupted runs are marked stopped on exit.
func registerRunner(registry *runner.Registry, batches *server.Batches) {
	registry.Register(batches)
}
