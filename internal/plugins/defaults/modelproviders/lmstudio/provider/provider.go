package provider

import (
	lmstudioconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/loader"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type specs struct {
	loader *loader.Loader
}

// Register registers LM Studio's kind. Its loader makes LM Studio load the model before a request goes out
func Register(registry *provider.Registry, l *loader.Loader) {
	registry.Register(specs{loader: l})
}

func (s specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Prepare:            s.loader.Prepare,
		Name:               lmstudioconfig.Name,
		Rank:               9,
		Shape:              shape,
		Carriers:           []string{"reasoning_content", "reasoning"},
		DisplayName:        lmstudioconfig.Title,
		Description:        "Models run on this computer",
		BaseURL:            lmstudioconfig.BaseURL,
		BaseURLEnv:         lmstudioconfig.BaseURLEnv,
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{lmstudioconfig.APIKeyEnv},
		Aliases:            []string{"lm-studio", "lm_studio"},
		Local:              true,
		VisionToolMessages: true,
		Settings:           lmstudioconfig.Settings(),
	}}
}
