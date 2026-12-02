package aigateway

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/aigateway/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/aigateway/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/aigateway/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/aigateway/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	tokenizers.Register(registries.Tokenizers)
}
