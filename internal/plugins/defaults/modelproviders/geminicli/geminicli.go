package geminicli

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/geminicli/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/geminicli/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/geminicli/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/geminicli/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/geminicli/provider"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	app.Register(registries.Connectors)
	cli.Register(registries.SignIns)
}
