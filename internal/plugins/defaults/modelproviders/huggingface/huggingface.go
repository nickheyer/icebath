package huggingface

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/huggingface/models"
)

func Register(registries *plugins.Registries) {
	registerProvider(registries.Provider)
	registerCredentials(registries.Credentials)
	models.Register(registries.Models)
	registerTokenizers(registries.Tokenizers)
}
