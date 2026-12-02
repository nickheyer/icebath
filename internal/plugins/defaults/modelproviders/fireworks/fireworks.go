package fireworks

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/fireworks/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/fireworks/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/fireworks/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/fireworks/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	tokenizers.Register(registries.Tokenizers)
}
