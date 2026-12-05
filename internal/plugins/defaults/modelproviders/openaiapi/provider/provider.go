package provider

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	openaiapiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openaiapi/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := openaiapiconfig.BaseURL
	return []provider.Spec{{
		Name:               openaiapiconfig.Name,
		ReservedTools:      []string{"tool_search"},
		DisplayName:        openaiapiconfig.Title,
		Rank:               2,
		Description:        "GPT models",
		BaseURL:            base,
		BaseURLEnv:         openaiapiconfig.BaseURLEnv,
		ModelsURL:          provider.ModelsURL(base),
		Mode:               provider.ModeCodexResponses,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{openaiapiconfig.APIKeyEnv},
		DefaultModel:       openaiapiconfig.DefaultModel,
		VisionToolMessages: true,
		ModelsDevID:        "openai",
		ModelMetadata:      map[string]map[string]any{"gpt-6-astra": {"limit": map[string]any{"context": float64(1_050_000), "output": float64(128_000)}, "modalities": map[string]any{"input": []any{"text", "image"}, "output": []any{"text"}}, "tool_call": true, "reasoning": true, "family": "gpt-6"}},
		Prices:             prices,
		TierPrices:         map[string]map[string]provider.Price{"ultrafast": ultrafast, "flex": flex, "priority": priority, "fast": priority},
		ListPrices:         "openai.com",
		Billing:            []provider.Billing{{Label: "OpenAI", URL: "https://platform.openai.com/settings/organization/billing"}},
		HeaderSources:      openaiapiconfig.Headers,
		Settings: []config.Setting{
			{Key: openaiapiconfig.Organization, Title: "Organization", About: "OpenAI organization billed for the requests.",
				Help: "Leave empty to use OPENAI_ORG_ID with OpenAI's own address. The ID is in your OpenAI dashboard settings.", Default: ""},
			{Key: openaiapiconfig.Project, Title: "Project", About: "OpenAI project billed and limited for the requests.",
				Help: "Leave empty to use OPENAI_PROJECT_ID with OpenAI's own address. A project set here is sent to every address " +
					"this provider uses.", Default: ""},
		},
		StaticModels: []string{
			"gpt-6.1-sol", "gpt-6.1-sol-pro", "gpt-6-sol", "gpt-6-sol-pro", "gpt-6-luna", "gpt-6-luna-pro",
			"gpt-5.6-sol", "gpt-5.6-sol-pro", "gpt-5.6-terra", "gpt-5.6-terra-pro", "gpt-5.6-luna",
			"gpt-5.6-luna-pro", "gpt-5.5", "gpt-5.5-pro", "gpt-5.4", "gpt-5.4-mini", "gpt-5.4-nano",
			"gpt-5-mini", "gpt-5.3-codex", "gpt-4.1", "gpt-4o", "gpt-4o-mini",
		},
	}}
}
