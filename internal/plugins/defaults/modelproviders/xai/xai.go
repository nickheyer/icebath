package xai

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	xaiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/xai/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/xai/credentials"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/xai/models"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/xai/provider"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/xai/proxy"
)

func Register(registries *plugins.Registries) {
	xaiconfig.Register(registries.Config)
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	proxy.Register(registries.Proxy)
}
