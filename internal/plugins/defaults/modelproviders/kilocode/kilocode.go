package kilocode

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/kilocode/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/kilocode/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/kilocode/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/kilocode/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	tokenizers.Register(registries.Tokenizers)
}
