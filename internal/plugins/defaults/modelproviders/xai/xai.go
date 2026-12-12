package xai

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	xaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xai/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xai/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xai/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xai/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xai/proxy"
)

func Register(registries *plugins.Registries) {
	xaiconfig.Register(registries.Config)
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	registerCli(registries.SignIns)
	proxy.Register(registries.Proxy)
}
