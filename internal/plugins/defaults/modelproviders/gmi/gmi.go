package gmi

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/gmi/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/gmi/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/gmi/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/gmi/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	tokenizers.Register(registries.Tokenizers)
}
