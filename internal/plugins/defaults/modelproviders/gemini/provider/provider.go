package provider

import (
	geminiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/gemini/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := geminiconfig.BaseURL
	return []provider.Spec{{
		Name:                      geminiconfig.Name,
		Rank:                      3,
		ExtraBody:                 extraBody,
		Resolve:                   resolve,
		ReplaysToolCallSignatures: true,
		DisplayName:               geminiconfig.Title,
		Description:               "Google's models, with an AI Studio key",
		BaseURL:                   base,
		BaseURLEnv:                geminiconfig.BaseURLEnv,
		ModelsURL:                 provider.ModelsURL(base),
		Mode:                      provider.ModeChatCompletions,
		Auth:                      provider.AuthAPIKey,
		KeyHeader:                 provider.KeyGoogAPIKey,
		KeyEnv:                    []string{geminiconfig.GoogleAPIKeyEnv, geminiconfig.GeminiAPIKeyEnv},
		Aliases:                   []string{"google", "google-gemini", "google-ai-studio"},
		VisionToolMessages:        true,
		ModelsDevID:               "google",
		ListPrices:                "googleapis.com",
		Billing:                   []provider.Billing{{Label: "Google AI", URL: "https://aistudio.google.com/app/billing"}},
	}}
}
