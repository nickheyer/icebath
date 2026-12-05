package openai

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openai/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openai/generate"
)

func Register(registries *plugins.Registries) {
	services := generate.Register(registries.Generation, registries.Provider, registries.Credentials, registries.Models.Host())
	config.Register(registries.Config, registries.Provider, services.Qualities)
}
