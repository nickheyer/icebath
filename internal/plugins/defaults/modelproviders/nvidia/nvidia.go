package nvidia

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/nvidia/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/nvidia/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/nvidia/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/nvidia/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	tokenizers.Register(registries.Tokenizers)
}
