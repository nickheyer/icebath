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
