package provider

import (
	lmstudioconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/loader"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type specs struct {
	loader *loader.Loader
}

// Registers LM Studio's kind, whose model the loader has LM Studio load before a request goes out
func Register(registry *provider.Registry, l *loader.Loader) {
	registry.Register(specs{loader: l})
}

func (s specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Prepare:            s.loader.Prepare,
		Name:               lmstudioconfig.Name,
		Shape:              shape,
		Carriers:           []string{"reasoning_content", "reasoning"},
		DisplayName:        lmstudioconfig.Title,
		Description:        "Models that run on this computer in LM Studio",
		BaseURL:            lmstudioconfig.BaseURL,
		BaseURLEnv:         lmstudioconfig.BaseURLEnv,
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		AuthType:           provider.AuthTypeAPIKey,
		KeyEnv:             []string{lmstudioconfig.APIKeyEnv},
		Aliases:            []string{"lm-studio", "lm_studio"},
		DefaultModel:       lmstudioconfig.DefaultModel,
		Local:              true,
		VisionToolMessages: true,
		ProbeAlways:        true,
	}}
}
