package krea

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/krea/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/krea/generate"
)

func Register(registries *plugins.Registries) {
	services := generate.Register(registries.Generation)
	config.Register(registries.Config, services.Enhancers)
}
