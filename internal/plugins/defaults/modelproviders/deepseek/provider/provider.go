package provider

import (
	deepseekconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/deepseek/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:                       deepseekconfig.Name,
		Wording:                    wording,
		Rank:                       7,
		Shape:                      shape,
		EchoesReasoning:            true,
		DisplayName:                deepseekconfig.Title,
		SignupURL:                  "https://platform.deepseek.com/",
		BaseURL:                    deepseekconfig.BaseURL,
		BaseURLEnv:                 deepseekconfig.BaseURLEnv,
		ModelsURL:                  deepseekconfig.ModelsURL,
		Mode:                       provider.ModeChatCompletions,
		Auth:                       provider.AuthAPIKey,
		KeyEnv:                     []string{deepseekconfig.APIKeyEnv},
		Aliases:                    []string{"deep-seek"},
		VisionToolMessages:         true,
		UnsupportedResponseFormats: []string{"json_schema"},
		ModelsDevID:                deepseekconfig.Name,
		ListPrices:                 "deepseek.com",
		Billing:                    []provider.Billing{{Label: "DeepSeek", URL: "https://platform.deepseek.com/top_up"}},
	}}
}

// wording declares the content refusal DeepSeek's servers send.
var wording = []provider.Wording{{Reason: provider.ReasonContentPolicy, Phrases: []string{"content exists risk"}}}
