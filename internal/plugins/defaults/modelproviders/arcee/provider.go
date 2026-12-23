package arcee

import (
	arceeconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/arcee/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

type specs struct{}

func registerProvider(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:               arceeconfig.Name,
		DisplayName:        arceeconfig.Title,
		BaseURL:            arceeconfig.BaseURL,
		BaseURLEnv:         arceeconfig.BaseURLEnv,
		ModelsURL:          arceeconfig.ModelsURL,
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{arceeconfig.APIKeyEnv},
		Aliases:            []string{"arcee-ai", "arceeai"},
		VisionToolMessages: true,
		ModelsDevID:        arceeconfig.Name,
	}}
}
