package metaai

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/metaai/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/metaai/generate"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	generate.Register(registries.Generation, registries.Provider, registries.Credentials, registries.Models.Host())
}
