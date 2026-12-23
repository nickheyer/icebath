package githubcopilot

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/credentials"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/models"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/provider"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials, registries.Config)
	models.Register(registries.Models)
}
