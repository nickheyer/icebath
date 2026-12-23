package curator

import (
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	curatorconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/curator/config"
)

// Auxiliary model configuration for skill merge passes running in an isolated session.
type tasks struct{}

func registerAuxiliary(registry *auxiliary.Registry) {
	registry.Register(tasks{})
}

func (tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: curatorconfig.Task, Title: "Skill curator", About: "Model used to merge overlapping skills during curator runs",
		Order: 66, Session: true}}
}
