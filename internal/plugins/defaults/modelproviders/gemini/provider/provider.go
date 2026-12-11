package provider

import (
	geminiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/gemini/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type specs struct{}

// endpoints claims native AI Studio addresses as serving only generateContent, and holds the same for the kind's own routes to Vertex AI
// express, whose addresses the Vertex AI kind claims.
var endpoints = []provider.Endpoint{{Match: geminiconfig.Studio, Mode: provider.ModeGeminiNative, Only: true},
	{Match: geminiconfig.Express, Mode: provider.ModeGeminiNative, Only: true, Private: true}}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := geminiconfig.BaseURL
	return []provider.Spec{{
		Name:                      geminiconfig.Name,
		Wording:                   wording,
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
		Endpoints:                 endpoints,
		Billing:                   []provider.Billing{{Label: "Google AI", URL: "https://aistudio.google.com/app/billing"}},
		Codes: map[string]provider.Reason{"unavailable": provider.ReasonOverloaded, "deadline_exceeded": provider.ReasonTimeout,
			"internal": provider.ReasonServerError},
	}}
}

// wording declares how Google's servers refuse an invalid key with HTTP 400: in the message, and as an ErrorInfo reason.
var wording = []provider.Wording{{Reason: provider.ReasonAuth, Phrases: []string{"api key not valid", "api_key_invalid"},
	Details: []string{"API_KEY_INVALID"}}}
