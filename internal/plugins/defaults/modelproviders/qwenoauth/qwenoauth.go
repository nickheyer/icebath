package qwenoauth

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/qwenoauth/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/qwenoauth/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/qwenoauth/provider"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	registerModels(registries.Models)
	app.Register(registries.Connectors)
	registerCli(registries.SignIns)
}
