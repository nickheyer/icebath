package fireworks

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	fireworksconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/fireworks/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/fireworks/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/fireworks/provider"
)

func Register(registries *plugins.Registries) {
	fireworksconfig.Register(registries.Config)
	provider.Register(registries.Provider)
	registerCredentials(registries.Credentials)
	models.Register(registries.Models)
}
