package tencenttokenhub

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/tencenttokenhub/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/tencenttokenhub/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/tencenttokenhub/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/tencenttokenhub/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	tokenizers.Register(registries.Tokenizers)
}
