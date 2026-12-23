package gmi

import (
	gmiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/gmi/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

type specs struct{}

func registerProvider(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := gmiconfig.BaseURL
	return []provider.Spec{{
		Name:               gmiconfig.Name,
		DisplayName:        gmiconfig.Title,
		Description:        "Hosted models from multiple providers",
		SignupURL:          "https://www.gmicloud.ai/",
		BaseURL:            base,
		BaseURLEnv:         gmiconfig.BaseURLEnv,
		ModelsURL:          provider.ModelsURL(base),
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{gmiconfig.APIKeyEnv},
		Aliases:            []string{"gmi-cloud", "gmicloud"},
		Headers:            map[string]string{"User-Agent": provider.UserAgent("IcebathAgent")},
		VisionToolMessages: true,
		ModelsDevID:        "gmicloud",
	}}
}
