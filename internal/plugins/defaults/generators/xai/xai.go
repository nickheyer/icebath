package xai

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/xai/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/xai/generate"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/xai/tools"
)

func Register(registries *plugins.Registries) {
	services := generate.Register(registries.Generation, registries.Provider, registries.Credentials)
	config.Register(registries.Config, services.Resolutions)
	tools.Register(registries.Tools, services)
}
