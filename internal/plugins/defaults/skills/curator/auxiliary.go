package curator

import (
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	curatorconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator/config"
)

// The helper model of the merge pass, which runs as a session of its own
type tasks struct{}

func registerAuxiliary(registry *auxiliary.Registry) {
	registry.Register(tasks{})
}

func (tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: curatorconfig.Task, Title: "Skill curator", About: "The model that merges skills that overlap when the curator runs",
		Order: 66, Session: true}}
}
