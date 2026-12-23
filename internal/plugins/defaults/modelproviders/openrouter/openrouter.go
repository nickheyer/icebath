package openrouter

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/credentials"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/models"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/provider"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
}
