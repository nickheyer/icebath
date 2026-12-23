package minimax

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/minimax/credentials"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/minimax/models"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/minimax/provider"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
}
