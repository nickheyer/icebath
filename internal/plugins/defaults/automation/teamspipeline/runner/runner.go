package runner

import (
	"github.com/nickheyer/icebath/internal/plugins/defaults/automation/teamspipeline/pipeline"
	"github.com/nickheyer/icebath/internal/runner"
)

// The meetings are run by a service of the icebath, which looks after the subscriptions too; it is the source the deliveries of the
// summaries name
func Register(registry *runner.Registry, teams *pipeline.Pipeline) {
	registry.Register(teams)
}
