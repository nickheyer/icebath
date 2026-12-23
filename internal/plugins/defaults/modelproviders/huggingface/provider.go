package huggingface

import (
	huggingfaceconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/huggingface/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

type specs struct{}

func registerProvider(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := huggingfaceconfig.BaseURL
	return []provider.Spec{{
		Name:               huggingfaceconfig.Name,
		Wording:            wording,
		DisplayName:        huggingfaceconfig.Title,
		Description:        "Open models using a Hugging Face token",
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

// wording declares the context overflow Text Generation Inference servers report as a validation error.
var wording = []provider.Wording{{Reason: provider.ReasonContextOverflow,
	Phrases: []string{"`inputs` tokens + `max_new_tokens`", "`inputs` must have less than"}}}
