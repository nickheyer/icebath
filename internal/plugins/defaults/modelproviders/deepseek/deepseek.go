package deepseek

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/deepseek/provider"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	registerCredentials(registries.Credentials)
	registerModels(registries.Models)
}
