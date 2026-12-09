package provider

import (
	openrouterconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:               openrouterconfig.Name,
		Rank:               4,
		Settings:           settings(),
		ExtraBody:          extraBody,
		Shape:              shape,
		RequestHeaders:     headers,
		DefaultReasoning:   defaultReasoning,
		Carriers:           []string{"reasoning_content", "reasoning", "reasoning_details"},
		DisplayName:        openrouterconfig.Title,
		Description:        "Many companies' models behind one API key or OpenRouter sign-in",
		SignupURL:          "https://openrouter.ai/keys",
		BaseURL:            openrouterconfig.BaseURL,
		BaseURLEnv:         openrouterconfig.BaseURLEnv,
		ModelsURL:          openrouterconfig.ModelsURL,
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{openrouterconfig.APIKeyEnv},
		Aliases:            []string{"or", "open-router"},
		Headers:            map[string]string{"HTTP-Referer": "https://github.com/nickheyer/icebath", "X-Title": "Icebath Agent"},
		Aggregator:         true,
		VisionToolMessages: true,
		ForwardMaxTokens:   true,
		SkipEmptyRetry:     true,
		CacheHeader:        "X-OpenRouter-Cache-Status",
		ModelsDevID:        openrouterconfig.Name,
		Billing:            []provider.Billing{{Label: "OpenRouter", URL: "https://openrouter.ai/settings/credits"}},
		AccountUsage:       accountUsage,
	}}
}
