package auxiliary

import (
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	trajectoriesconfig "github.com/nickheyer/icebath/v2/internal/trajectories/config"
)

type tasks struct{}

// The helper job that writes the summaries a compression of trajectories puts in the place of their middle, with its settings under the
// helper models
func Register(host *auxiliary.Auxiliary) {
	host.Register(tasks{})
}

func (tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: trajectoriesconfig.Task, Title: "Trajectory summaries",
		About: "The model that summarizes the middle of long trajectories", Order: 70, Timeout: 120}}
}
