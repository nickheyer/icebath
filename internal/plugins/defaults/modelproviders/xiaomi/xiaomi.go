package xiaomi

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xiaomi/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xiaomi/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xiaomi/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xiaomi/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	tokenizers.Register(registries.Tokenizers)
}
