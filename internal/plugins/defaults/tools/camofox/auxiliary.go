package camofox

import (
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	camofoxconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/camofox/config"
)

type tasks struct{}

func registerAuxiliary(registry *auxiliary.Registry) {
	registry.Register(tasks{})
}

func (tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: camofoxconfig.Task, Title: "Camofox browser vision", About: "The model that reads screenshots of the Camofox browser",
		Order: 70, Inherit: "vision", Vision: true}}
}
