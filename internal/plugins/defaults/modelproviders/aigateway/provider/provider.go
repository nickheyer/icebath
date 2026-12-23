package provider

import (
	aigatewayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/aigateway/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := aigatewayconfig.BaseURL
	return []provider.Spec{{
		Name:               aigatewayconfig.Name,
		Shape:              shape,
		Carriers:           []string{"reasoning_content", "reasoning", "reasoning_details"},
		DefaultReasoning:   defaultReasoning,
		DisplayName:        aigatewayconfig.Title,
		Description:        "Multiple providers behind a single API key",
		BaseURL:            base,
		BaseURLEnv:         aigatewayconfig.BaseURLEnv,
		ModelsURL:          provider.ModelsURL(base),
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{aigatewayconfig.APIKeyEnv},
		Aliases:            []string{"vercel", "vercel-ai-gateway", "ai_gateway", "aigateway"},
		Headers:            map[string]string{"HTTP-Referer": "https://github.com/lotekrelay/icebath", "X-Title": "Icebath Agent"},
		Aggregator:         true,
		VisionToolMessages: true,
		ModelsDevID:        "vercel",
	}}
}
