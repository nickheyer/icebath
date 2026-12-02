package deepseek

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/deepseek/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/deepseek/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/deepseek/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/deepseek/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	tokenizers.Register(registries.Tokenizers)
}
