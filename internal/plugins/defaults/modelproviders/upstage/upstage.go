package upstage

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/upstage/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/upstage/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/upstage/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/upstage/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	tokenizers.Register(registries.Tokenizers)
}
