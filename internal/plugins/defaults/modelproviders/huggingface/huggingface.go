package huggingface

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/huggingface/credentials"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/huggingface/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/huggingface/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/huggingface/tokenizers"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
	credentials.Register(registries.Credentials)
	models.Register(registries.Models)
	tokenizers.Register(registries.Tokenizers)
}
