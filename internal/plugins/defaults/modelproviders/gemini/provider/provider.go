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
		Description:               "Google Gemini models via AI Studio",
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
		GeminiService:             provider.GeminiStudio,
		AddressMode:               addressMode,
		Billing:                   []provider.Billing{{Label: "Google AI", URL: "https://aistudio.google.com/app/billing"}},
		Codes: map[string]provider.Reason{"unavailable": provider.ReasonOverloaded, "deadline_exceeded": provider.ReasonTimeout,
			"internal": provider.ReasonServerError},
	}}
}

// addressMode selects ModeGeminiNative for native Google AI Studio or Vertex AI URLs.
func addressMode(address string) provider.APIMode {
	if provider.NativeGemini(address) {
		return provider.ModeGeminiNative
	}
	return ""
}
