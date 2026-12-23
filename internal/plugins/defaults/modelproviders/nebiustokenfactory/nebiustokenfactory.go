package nebiustokenfactory

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/nebiustokenfactory/models"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/nebiustokenfactory/provider"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	registerCredentials(registries.Credentials)
	models.Register(registries.Models)
}
