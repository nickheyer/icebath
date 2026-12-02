package zai

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/zai/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/zai/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/zai/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/zai/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials, registries.Config)
	models.Register(registries.Models)
	tokenizers.Register(registries.Tokenizers)
}
