package qwenoauth

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	qwenoauthconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/qwenoauth/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/qwenoauth/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/qwenoauth/provider"
)

func Register(registries *plugins.Registries) {
	qwenoauthconfig.Register(registries.Config)
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	registerModels(registries.Models)
	registerCli(registries.SignIns)
}
