package provider

import (
	tencenttokenhubconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/tencenttokenhub/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:               tencenttokenhubconfig.TokenHubName,
		DefaultReasoning:   defaultReasoning,
		Shape:              shape,
		Carriers:           []string{"reasoning_content", "reasoning_details"},
		Hostnames:          []string{"tokenhub.tencentmaas.com", "tokenhub-intl.tencentcloudmaas.com"},
		DisplayName:        tencenttokenhubconfig.TokenHubTitle,
		BaseURL:            tencenttokenhubconfig.TokenHubBaseURL,
		BaseURLEnv:         tencenttokenhubconfig.TokenHubBaseURLEnv,
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{tencenttokenhubconfig.TokenHubAPIKeyEnv},
		Aliases:            []string{"tencent", "tokenhub", "tencent-cloud", "tencentmaas"},
		VisionToolMessages: true,
	}, {
		Name:               tencenttokenhubconfig.TokenPlanName,
		DisplayName:        tencenttokenhubconfig.TokenPlanTitle,
		Description:        "TokenPlan models using your plan API key",
		BaseURL:            tencenttokenhubconfig.TokenPlanBaseURL,
		BaseURLEnv:         tencenttokenhubconfig.TokenPlanBaseURLEnv,
		ModelsURL:          tencenttokenhubconfig.TokenPlanModelsURL,
		Mode:               provider.ModeAnthropicMessages,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{tencenttokenhubconfig.TokenPlanAPIKeyEnv},
		Aliases:            []string{"tokenplan", "tencent-lkeap"},
		VisionToolMessages: true,
	}}
}
