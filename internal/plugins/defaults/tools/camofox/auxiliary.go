package camofox

import (
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	camofoxconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/camofox/config"
)

type tasks struct{}

func registerAuxiliary(registry *auxiliary.Registry) {
	registry.Register(tasks{})
}

func (tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: camofoxconfig.Task, Title: "Camofox browser vision", About: "Vision model for Camofox browser screenshots",
		Order: 70, Inherit: "vision", Vision: true}}
}
