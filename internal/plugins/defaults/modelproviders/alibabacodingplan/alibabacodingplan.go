package alibabacodingplan

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibabacodingplan/provider"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	registerCredentials(registries.Credentials)
	registerModels(registries.Models)
}
