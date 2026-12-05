package provider

import (
	"strings"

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
		DottedModels:              true,
		PerModelMode:              mode,
		ExtraBody:                 extraBody,
		ReplaysToolCallSignatures: true,
		DisplayName:               vertexconfig.Title,
		Description:               "Gemini and Claude models, with your Google Cloud credentials",
		BaseURL:                   vertexconfig.BaseURL,
		Mode:                      provider.ModeChatCompletions,
		Auth:                      provider.AuthGCPOAuth,
		Aliases:                   []string{"google-vertex", "vertex-ai", "gcp-vertex", "vertexai"},
		DefaultModel:              vertexconfig.DefaultModel,
		VisionToolMessages:        true,
		StaticModels:              []string{"google/gemini-3.8-flash", "google/gemini-4-argon", "google/gemini-3.7-flash", "google/gemini-3.1-pro-preview", "google/gemini-3-pro-preview", "google/gemini-3.6-flash", "google/gemini-3.5-flash", "google/gemini-3.5-flash-lite", "google/gemini-3-flash-preview", "google/gemini-3.1-flash-lite-preview", "google/gemini-3.1-flash-lite"},
		Prices:                    provider.GeminiPrices,
		ListPrices:                "googleapis.com",
		DefaultAuxModel:           "google/gemini-3.6-flash",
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

// Claude on Vertex is served only by Anthropic's publisher endpoint, over the Anthropic Messages API. Every other model by the OpenAI
// compatible one
func mode(model string) provider.APIMode {
	if strings.Contains(strings.ToLower(model), "claude") {
		return provider.ModeAnthropicMessages
	}
	return provider.ModeChatCompletions
}
