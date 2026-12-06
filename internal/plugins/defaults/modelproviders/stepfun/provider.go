package stepfun

import (
	stepfunconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/stepfun/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type specs struct{}

func registerProvider(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:               stepfunconfig.Name,
		DisplayName:        stepfunconfig.Title,
		Description:        "StepFun's models, with your plan's key",
		BaseURL:            stepfunconfig.BaseURL,
		BaseURLEnv:         stepfunconfig.BaseURLEnv,
		ModelsURL:          stepfunconfig.ModelsURL,
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{stepfunconfig.APIKeyEnv},
		Aliases:            []string{"stepfun-coding-plan"},
		VisionToolMessages: true,
		ModelsDevID:        stepfunconfig.Name,
		MetadataHostnames:  []string{"api.stepfun.com"},
	}}
}
