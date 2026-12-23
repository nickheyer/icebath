package provider

import (
	upstageconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/upstage/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:               upstageconfig.Name,
		Shape:              shape,
		DefaultReasoning:   defaultReasoning,
		Carriers:           []string{"reasoning_content", "reasoning"},
		DisplayName:        upstageconfig.Title,
		SignupURL:          "https://console.upstage.ai/api-keys",
		BaseURL:            upstageconfig.BaseURL,
		BaseURLEnv:         upstageconfig.BaseURLEnv,
		ModelsURL:          upstageconfig.ModelsURL,
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{upstageconfig.APIKeyEnv},
		VisionToolMessages: true,
		ModelsDevID:        "upstage",
	}}
}
