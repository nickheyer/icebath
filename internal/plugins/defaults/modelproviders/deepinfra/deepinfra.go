package deepinfra

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/deepinfra/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/deepinfra/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/deepinfra/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/deepinfra/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	tokenizers.Register(registries.Tokenizers)
}
