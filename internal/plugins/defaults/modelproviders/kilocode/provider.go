package kilocode

import (
	kilocodeconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/kilocode/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

type specs struct{}

func registerProvider(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := kilocodeconfig.BaseURL
	return []provider.Spec{{
		Name:               kilocodeconfig.Name,
		Carriers:           []string{"reasoning_content", "reasoning", "reasoning_details"},
		DisplayName:        kilocodeconfig.Title,
		Description:        "Models from multiple providers behind one API key",
		BaseURL:            base,
		BaseURLEnv:         kilocodeconfig.BaseURLEnv,
		ModelsURL:          provider.ModelsURL(base),
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{kilocodeconfig.APIKeyEnv},
		Aliases:            []string{"kilo-code", "kilo", "kilo-gateway"},
		VisionToolMessages: true,
		ModelsDevID:        "kilo",
	}}
}
