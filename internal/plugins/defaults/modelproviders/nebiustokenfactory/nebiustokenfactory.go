package nebiustokenfactory

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/nebiustokenfactory/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/nebiustokenfactory/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/nebiustokenfactory/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/nebiustokenfactory/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	tokenizers.Register(registries.Tokenizers)
}
