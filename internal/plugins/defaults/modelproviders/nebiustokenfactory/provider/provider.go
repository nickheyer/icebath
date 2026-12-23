package provider

import (
	nebiustokenfactoryconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/nebiustokenfactory/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:               nebiustokenfactoryconfig.Name,
		Shape:              shape,
		DisplayName:        nebiustokenfactoryconfig.Title,
		Description:        "Hosted open models",
		SignupURL:          "https://tokenfactory.nebius.com/",
		BaseURL:            nebiustokenfactoryconfig.BaseURL,
		BaseURLEnv:         nebiustokenfactoryconfig.BaseURLEnv,
		ModelsURL:          nebiustokenfactoryconfig.ModelsURL,
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{nebiustokenfactoryconfig.APIKeyEnv, nebiustokenfactoryconfig.TokenFactoryAPIKeyEnv},
		Aliases:            []string{"nebius", "nebius-tokenfactory", "nebius-tf", "token-factory", "tokenfactory"},
		VisionToolMessages: true,
		ModelsDevID:        "nebius",
	}}
}
