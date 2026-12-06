package huggingface

import (
	huggingfaceconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/huggingface/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type specs struct{}

func registerProvider(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := huggingfaceconfig.BaseURL
	return []provider.Spec{{
		Name:               huggingfaceconfig.Name,
		DisplayName:        huggingfaceconfig.Title,
		Description:        "Open models, with a Hugging Face token",
		SignupURL:          "https://huggingface.co/settings/tokens",
		BaseURL:            base,
		BaseURLEnv:         huggingfaceconfig.BaseURLEnv,
		ModelsURL:          provider.ModelsURL(base),
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{huggingfaceconfig.APIKeyEnv},
		Aliases:            []string{"hf", "hugging-face", "huggingface-hub"},
		VisionToolMessages: true,
		ModelsDevID:        huggingfaceconfig.Name,
	}}
}
