package openrouter

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/openrouter/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/openrouter/generate"
)

func Register(registries *plugins.Registries) {
	services := generate.Register(registries.Generation, registries.Provider, registries.Credentials)
	config.Register(registries.Config, services.Offers)
}
