package deepinfra

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/deepinfra/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/deepinfra/generate"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	generate.Register(registries.Generation, registries.Provider, registries.Credentials, registries.Models.Host())
}
