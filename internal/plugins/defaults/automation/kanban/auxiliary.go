package kanban

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
)

// tasks registers auxiliary session models for task specification and decomposition.
type tasks struct{}

func registerAuxiliary(registry *auxiliary.Registry) {
	registry.Register(tasks{})
}

func (tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{
		{Name: kanbanconfig.SpecifyTask, Title: "Task specs", About: "Model that writes specifications for rough board tasks", Order: 85,
			Session: true, Settings: []config.Setting{limit("Time limit for writing one task's spec.", 2*time.Minute)}},
		{Name: kanbanconfig.DecomposeTask, Title: "Task splitting", About: "Model that splits rough tasks into routed subtasks", Order: 86,
			Session: true, Settings: []config.Setting{limit("Time limit for splitting one task.", 3*time.Minute)}},
		{Name: kanbanconfig.EstimateTask, Title: "Task estimates", About: "Rough token and size estimates for board tasks", Order: 87,
			Timeout: 60, Least: time.Second},
	}
}

// limit builds the timeout setting for an auxiliary task session.
func limit(about string, length time.Duration) config.Setting {
	return config.Setting{Key: auxiliaryconfig.Timeout, Title: "Time limit", About: about, Default: length, Min: config.Bound(time.Second),
		Advanced: true}
}
