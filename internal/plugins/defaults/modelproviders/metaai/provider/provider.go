package provider

import (
	metaaiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/metaai/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := metaaiconfig.BaseURL
	return []provider.Spec{{
		Name:             metaaiconfig.Name,
		Shape:            shape,
		DisplayName:      metaaiconfig.Title,
		Description:      "Meta's own models",
		SignupURL:        "https://developer.meta.com/ai/",
		BaseURL:          base,
		BaseURLEnv:       metaaiconfig.BaseURLEnv,
		ModelsURL:        provider.ModelsURL(base),
		Mode:             provider.ModeCodexResponses,
		Endpoints:        []provider.Endpoint{{Hosts: []string{httpx.BaseHost(base)}, Mode: provider.ModeCodexResponses}},
		Auth:             provider.AuthAPIKey,
		KeyEnv:           []string{metaaiconfig.APIKeyEnv, metaaiconfig.MetaAPIKeyEnv, metaaiconfig.MetaModelAPIKeyEnv},
		Aliases:          []string{"meta", "model-api", "msl"},
		Vision:           true,
		RefuseToolImages: true,
		DefaultMaxTokens: 16384,
		ModelsDevID:      "meta",
		CacheRetention:   "24h",
	}}
}
