package teamspipeline

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// The meetings are run by a service of the icebath, which looks after the subscriptions too. It is the source the deliveries of the
// summaries name
func registerRunner(registry *runner.Registry, teams *pipeline.Pipeline) {
	registry.Register(teams)
}
