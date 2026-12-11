package provider

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	vertexconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type specs struct{}

// endpoints claims native Vertex AI addresses as serving only generateContent, leaving OpenAI-compatible endpoint paths alone, holds the
// same for the kind's own routes to AI Studio, whose addresses the Gemini kind claims, and rewrites Vertex AI addresses into their native
// base.
var endpoints = []provider.Endpoint{{Match: vertexconfig.Own, Mode: provider.ModeGeminiNative, Only: true},
	{Match: vertexconfig.Studio, Mode: provider.ModeGeminiNative, Only: true, Private: true},
	{Match: vertexconfig.Hosted, Base: vertexconfig.Base}}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:                      vertexconfig.Name,
		ExtraBody:                 extraBody,
		ReplaysToolCallSignatures: true,
		DisplayName:               vertexconfig.Title,
		Description:               "Model Garden models via Google Cloud credentials",
		BaseURL:                   vertexconfig.BaseURL,
		Mode:                      provider.ModeChatCompletions,
		Auth:                      provider.AuthGCPOAuth,
		Aliases:                   []string{"google-vertex", "vertex-ai", "gcp-vertex", "vertexai"},
		VisionToolMessages:        true,
		ModelsDevID:               "google-vertex",
		ListPrices:                "googleapis.com",
		MessagesPlatform:          provider.PlatformVertex,
		GeminiService:             provider.GeminiVertex,
		Endpoints:                 endpoints,
		Codes: map[string]provider.Reason{"unavailable": provider.ReasonOverloaded, "deadline_exceeded": provider.ReasonTimeout,
			"internal": provider.ReasonServerError},
		Settings: []config.Setting{
			{Key: vertexconfig.Project, Title: "Project", About: "Google Cloud project ID for requests.",
				Help: "Leave blank to use the project from your credentials.", Default: "", Empty: true, Env: []string{vertexconfig.ProjectEnv}},
			{Key: vertexconfig.Region, Title: "Region", About: "Google Cloud region for requests.",
				Help: "Global lets Google route requests to an available region.", Default: vertexconfig.DefaultRegion, Env: []string{vertexconfig.RegionEnv},
				Options: regions},
		},
		Account: []config.Setting{vertexconfig.KeyFile, vertexconfig.AccountProject},
	}}
}
