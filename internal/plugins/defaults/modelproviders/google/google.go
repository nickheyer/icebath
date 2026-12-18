package google

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	googleconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/google/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/google/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/google/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/google/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/google/terminal"
)

func Register(registries *plugins.Registries) {
	googleconfig.Register(registries.Config)
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	registerCli(registries.SignIns)
	terminal.Register(registries.Terminal)
}
