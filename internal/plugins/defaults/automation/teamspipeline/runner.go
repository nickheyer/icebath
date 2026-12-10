package teamspipeline

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// registerRunner registers the Teams pipeline as a runner service and delivery source.
func registerRunner(registry *runner.Registry, teams *pipeline.Pipeline) {
	registry.Register(teams)
}
