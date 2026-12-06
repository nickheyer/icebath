package nebiustokenfactory

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/nebiustokenfactory/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/nebiustokenfactory/provider"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	registerCredentials(registries.Credentials)
	models.Register(registries.Models)
}
