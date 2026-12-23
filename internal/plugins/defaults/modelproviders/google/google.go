package google

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	googleconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/credentials"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/models"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/provider"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/terminal"
)

func Register(registries *plugins.Registries) {
	googleconfig.Register(registries.Config)
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	terminal.Register(registries.Terminal)
}
