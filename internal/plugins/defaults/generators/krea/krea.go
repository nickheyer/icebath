package krea

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/krea/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/krea/generate"
)

func Register(registries *plugins.Registries) {
	services := generate.Register(registries.Generation)
	config.Register(registries.Config, services.Enhancers)
}
