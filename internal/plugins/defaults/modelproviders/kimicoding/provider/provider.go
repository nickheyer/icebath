package provider

import (
	kimicodingconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/kimicoding/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:               kimicodingconfig.GlobalName,
		Shape:              shape,
		RequestHeaders:     headers,
		EchoesReasoning:    true,
		Route:              codingRoute,
		KeyHeaders:         keyHeaders(),
		DisplayName:        kimicodingconfig.GlobalTitle,
		BaseURL:            kimicodingconfig.GlobalBaseURL,
		BaseURLEnv:         kimicodingconfig.GlobalBaseURLEnv,
		ModelsURL:          kimicodingconfig.GlobalModelsURL,
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{kimicodingconfig.GlobalAPIKeyEnv, kimicodingconfig.GlobalCodingAPIKeyEnv},
		Aliases:            []string{"kimi", "moonshot"},
		Headers:            map[string]string{"HTTP-Referer": "https://github.com/lotekrelay/icebath", "X-Title": "Icebath Agent", "User-Agent": provider.UserAgent("IcebathAgent"), "Accept-Encoding": "gzip"},
		VisionToolMessages: true,
		OmitTemperature:    true,
		DefaultMaxTokens:   32000,
		ModelsDevID:        "moonshotai",
		MetadataHostnames:  []string{"api.kimi.com"},
		Endpoints:          []provider.Endpoint{coding},
		Billing:            []provider.Billing{{Label: "Moonshot AI", URL: "https://platform.moonshot.ai/console/pay"}},
	}, {
		Name:               kimicodingconfig.CNName,
		Shape:              shape,
		RequestHeaders:     headers,
		EchoesReasoning:    true,
		Route:              codingRoute,
		KeyHeaders:         keyHeaders(),
		DisplayName:        kimicodingconfig.CNTitle,
		BaseURL:            kimicodingconfig.CNBaseURL,
		ModelsURL:          kimicodingconfig.CNModelsURL,
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{kimicodingconfig.CNAPIKeyEnv},
		Aliases:            []string{"kimi-cn", "moonshot-cn"},
		Headers:            map[string]string{"HTTP-Referer": "https://github.com/lotekrelay/icebath", "X-Title": "Icebath Agent", "User-Agent": provider.UserAgent("IcebathAgent"), "Accept-Encoding": "gzip"},
		VisionToolMessages: true,
		OmitTemperature:    true,
		DefaultMaxTokens:   32000,
		ModelsDevID:        "moonshotai-cn",
	}}
}
