package opencodezen

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/opencodezen/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/opencodezen/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/opencodezen/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/opencodezen/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	tokenizers.Register(registries.Tokenizers)
}
