package vertex

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/provider"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	app.Register(registries.Connectors)
	cli.Register(registries.SignIns)
}
