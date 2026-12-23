package novita

import (
	novitaconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/novita/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

type specs struct{}

func registerProvider(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := novitaconfig.BaseURL
	return []provider.Spec{{
		Name:               novitaconfig.Name,
		Carriers:           []string{"reasoning_content", "reasoning_details"},
		DisplayName:        novitaconfig.Title,
		Description:        "Hosted open models",
		SignupURL:          "https://novita.ai/settings/key-management",
		BaseURL:            base,
		BaseURLEnv:         novitaconfig.BaseURLEnv,
		ModelsURL:          provider.ModelsURL(base),
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{novitaconfig.APIKeyEnv},
		Aliases:            []string{"novita-ai", "novitaai"},
		VisionToolMessages: true,
		ModelsDevID:        "novita-ai",
	}}
}
