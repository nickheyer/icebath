package provider

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	vertexconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:                      vertexconfig.Name,
		ExtraBody:                 extraBody,
		ReplaysToolCallSignatures: true,
		DisplayName:               vertexconfig.Title,
		Description:               "Model Garden models, with your Google Cloud credentials",
		BaseURL:                   vertexconfig.BaseURL,
		Mode:                      provider.ModeChatCompletions,
		Auth:                      provider.AuthGCPOAuth,
		Aliases:                   []string{"google-vertex", "vertex-ai", "gcp-vertex", "vertexai"},
		VisionToolMessages:        true,
		ModelsDevID:               "google-vertex",
		ListPrices:                "googleapis.com",
		MessagesPlatform:          provider.PlatformVertex,
		GeminiService:             provider.GeminiVertex,
		AddressMode:               addressMode,
		Codes: map[string]provider.Reason{"unavailable": provider.ReasonOverloaded, "deadline_exceeded": provider.ReasonTimeout,
			"internal": provider.ReasonServerError},
		Settings: []config.Setting{
			{Key: vertexconfig.Project, Title: "Project", About: "Google Cloud project ID for requests.",
				Help: "Leave empty to use your sign-in's project.", Default: "", Empty: true, Env: []string{vertexconfig.ProjectEnv}},
			{Key: vertexconfig.Region, Title: "Region", About: "Google Cloud region for requests.",
				Help: "Global lets Google pick the region that serves the model.", Default: vertexconfig.DefaultRegion, Env: []string{vertexconfig.RegionEnv},
				Options: regions},
		},
		Account: []config.Setting{vertexconfig.KeyFile, vertexconfig.AccountProject},
	}}
}

// addressMode returns the native Gemini API for a Vertex AI address of Google's own Gemini API, which takes no other, and empty for its
// OpenAI compatible endpoints and every other address
func addressMode(address string) provider.APIMode {
	if provider.NativeGemini(address) {
		return provider.ModeGeminiNative
	}
	return ""
}
