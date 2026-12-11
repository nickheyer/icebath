package vertex

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	vertexconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/terminal"
)

func Register(registries *plugins.Registries) {
	vertexconfig.Register(registries.Config)
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	registerCli(registries.SignIns)
	terminal.Register(registries.Terminal)
}
