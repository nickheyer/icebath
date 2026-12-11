package gemini

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	geminiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/gemini/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/gemini/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/gemini/provider"
)

func Register(registries *plugins.Registries) {
	geminiconfig.Register(registries.Config)
	provider.Register(registries.Provider)
	registerCredentials(registries.Credentials)
	models.Register(registries.Models)
}
