package commandcode

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/commandcode/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/commandcode/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/commandcode/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/commandcode/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	tokenizers.Register(registries.Tokenizers)
}
