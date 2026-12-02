package arcee

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/arcee/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/arcee/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/arcee/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/arcee/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	tokenizers.Register(registries.Tokenizers)
}
