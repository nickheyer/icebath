package router

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/router/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/router/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/router/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/router/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	tokenizers.Register(registries.Tokenizers)
}
