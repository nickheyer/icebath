package huggingface

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	huggingfaceconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/huggingface/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/huggingface/models"
)

func Register(registries *plugins.Registries) {
	huggingfaceconfig.Register(registries.Config)
	registerProvider(registries.Provider)
	registerCredentials(registries.Credentials)
	models.Register(registries.Models)
	registerTokenizers(registries.Tokenizers)
}
