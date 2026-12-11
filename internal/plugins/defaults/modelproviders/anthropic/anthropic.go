package anthropic

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	anthropicconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/anthropic/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/anthropic/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/anthropic/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/anthropic/provider"
)

func Register(registries *plugins.Registries) {
	anthropicconfig.Register(registries.Config)
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	registerCli(registries.SignIns)
}
