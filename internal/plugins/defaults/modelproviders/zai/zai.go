package zai

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	zaiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/zai/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/zai/credentials"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/zai/provider"
)

func Register(registries *plugins.Registries) {
	zaiconfig.Register(registries.Config)
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials, registries.Config)
	registerModels(registries.Models)
}
