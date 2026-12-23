package provider

import (
	zaiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/zai/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:               zaiconfig.Name,
		Shape:              shape,
		Backoff:            backoff,
		Classify:           classify,
		DisplayName:        zaiconfig.Title,
		Description:        "Models from Zhipu AI",
		SignupURL:          "https://z.ai/",
		BaseURL:            zaiconfig.BaseURL,
		BaseURLEnv:         zaiconfig.BaseURLEnv,
		ModelsURL:          zaiconfig.ModelsURL,
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{zaiconfig.APIKeyEnv, zaiconfig.ZAIAPIKeyEnv, zaiconfig.ZDotAIAPIKeyEnv},
		Aliases:            []string{"z-ai", "z.ai", "zhipu"},
		VisionToolMessages: true,
		ModelsDevID:        zaiconfig.Name,
		MetadataHostnames:  []string{"open.bigmodel.cn"},
	}}
}
