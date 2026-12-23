package alibaba

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	alibabaconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/credentials"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/provider"
)

func Register(registries *plugins.Registries) {
	alibabaconfig.Register(registries.Config)
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	registerModels(registries.Models)
	registerPrompt(registries.Prompt)
}
