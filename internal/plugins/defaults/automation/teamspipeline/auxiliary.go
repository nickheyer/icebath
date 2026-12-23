package teamspipeline

import (
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
)

type tasks struct{}

// registerAuxiliary registers the meeting summary helper model task.
func registerAuxiliary(registry *auxiliary.Registry) {
	registry.Register(tasks{})
}

func (tasks) Tasks() []auxiliary.Task {
	return pipeline.Tasks()
}
