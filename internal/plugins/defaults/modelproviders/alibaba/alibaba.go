package alibaba

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/prompt"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	prompt.Register(registries.Prompt)
	tokenizers.Register(registries.Tokenizers)
}
