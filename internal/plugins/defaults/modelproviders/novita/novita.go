package novita

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/novita/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/novita/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/novita/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/novita/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	tokenizers.Register(registries.Tokenizers)
}
