package antigravity

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/antigravity/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/antigravity/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/antigravity/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/antigravity/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/antigravity/provider"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	app.Register(registries.Connectors)
	cli.Register(registries.SignIns)
}
