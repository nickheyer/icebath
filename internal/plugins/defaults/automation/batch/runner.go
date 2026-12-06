package batch

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/server"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// The batches name the runs of their rows, keep a row whose run an icebath that ended cut off as stopped in its session, and hold the
// batches going on as a service of this icebath, which stops them as icebath stops
func registerRunner(registry *runner.Registry, batches *server.Batches) {
	registry.Register(batches)
}
