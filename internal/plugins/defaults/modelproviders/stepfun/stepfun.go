package stepfun

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
)

func Register(registries *plugins.Registries) {
	registerProvider(registries.Provider)
	registerCredentials(registries.Credentials)
	registerModels(registries.Models)
}
