package auxiliary

import (
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	trajectoriesconfig "github.com/lotekrelay/icebath/v2/internal/trajectories/config"
)

type tasks struct{}

// Register adds the trajectory summary auxiliary task.
func Register(host *auxiliary.Auxiliary) {
	host.Register(tasks{})
}

func (tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: trajectoriesconfig.Task, Title: "Trajectory summaries",
		About: "Summarizes the middle of long trajectories", Order: 70, Timeout: 120}}
}
