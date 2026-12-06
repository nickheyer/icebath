package kanban

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
)

// The helper models of the board, each run as a session of its own: the one that writes up the tasks people drop into triage, and the
// one that splits them into tasks routed to profiles
type tasks struct{}

func registerAuxiliary(registry *auxiliary.Registry) {
	registry.Register(tasks{})
}

func (tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{
		{Name: kanbanconfig.SpecifyTask, Title: "Task specs", About: "The model that writes specs for rough board tasks", Order: 85,
			Session: true, Settings: []config.Setting{limit("Time limit for writing one task's spec.", 2*time.Minute)}},
		{Name: kanbanconfig.DecomposeTask, Title: "Task splitting", About: "The model that splits rough tasks into routed tasks", Order: 86,
			Session: true, Settings: []config.Setting{limit("Time limit for splitting one task.", 3*time.Minute)}},
	}
}

// Setting of how long one session of a helper task may run, which the task keeps as one of its own: a task run as a session has only its
// provider, model, effort and speed from what every task keeps
func limit(about string, length time.Duration) config.Setting {
	return config.Setting{Key: auxiliaryconfig.Timeout, Title: "Time limit", About: about, Default: length, Min: config.Bound(time.Second),
		Advanced: true}
}
