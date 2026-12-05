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
		Description:        "OpenAI's models, billed to your API key",
		BaseURL:            base,
		BaseURLEnv:         openaiapiconfig.BaseURLEnv,
		ModelsURL:          provider.ModelsURL(base),
		Mode:               provider.ModeCodexResponses,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{openaiapiconfig.APIKeyEnv},
		VisionToolMessages: true,
		ModelsDevID:        "openai",
		Encoding:           "o200k_base",
		ListPrices:         "openai.com",
		TierShares:         map[string]string{"flex": "0.5"},
		Billing:            []provider.Billing{{Label: "OpenAI", URL: "https://platform.openai.com/settings/organization/billing"}},
		HeaderSources:      openaiapiconfig.Headers,
		Settings: []config.Setting{
			{Key: openaiapiconfig.Organization, Title: "Organization", About: "OpenAI organization billed for the requests.",
				Help: "Leave empty to use OPENAI_ORG_ID with OpenAI's own address. The ID is in your OpenAI dashboard settings.", Default: ""},
			{Key: openaiapiconfig.Project, Title: "Project", About: "OpenAI project billed and limited for the requests.",
				Help: "Leave empty to use OPENAI_PROJECT_ID with OpenAI's own address. A project set here is sent to every address " +
					"this provider uses.", Default: ""},
		},
	}}
}
