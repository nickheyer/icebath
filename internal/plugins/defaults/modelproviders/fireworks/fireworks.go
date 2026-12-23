package fireworks

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	fireworksconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/fireworks/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/fireworks/models"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/fireworks/provider"
)

func Register(registries *plugins.Registries) {
	fireworksconfig.Register(registries.Config)
	provider.Register(registries.Provider)
	registerCredentials(registries.Credentials)
	models.Register(registries.Models)
}
