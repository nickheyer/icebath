package kimicoding

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/kimicoding/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/kimicoding/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/kimicoding/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/kimicoding/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	tokenizers.Register(registries.Tokenizers)
}
