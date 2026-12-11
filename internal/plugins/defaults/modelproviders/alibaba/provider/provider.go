package provider

import (
	alibabaconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:               alibabaconfig.IntlName,
		Wording:            wording,
		Shape:              Shape,
		DisplayName:        alibabaconfig.IntlTitle,
		Description:        "Alibaba Cloud Model Studio models using a DashScope API key",
		BaseURL:            alibabaconfig.IntlBaseURL,
		BaseURLEnv:         alibabaconfig.DashScopeBaseURLEnv,
		ModelsURL:          alibabaconfig.IntlModelsURL,
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{alibabaconfig.DashScopeAPIKeyEnv},
		Aliases:            []string{"dashscope", "alibaba-cloud", "qwen-dashscope", "aliyun"},
		VisionToolMessages: true,
		CacheCeiling:       transportconfig.CacheShort,
		ModelsDevID:        alibabaconfig.IntlName,
		MetadataHostnames:  []string{"dashscope.aliyuncs.com", "dashscope-intl.aliyuncs.com"},
	}, {
		Name:               alibabaconfig.CNName,
		Shape:              Shape,
		DisplayName:        alibabaconfig.CNTitle,
		ModelsDevID:        alibabaconfig.CNName,
		Description:        "Alibaba Cloud Model Studio models using a DashScope API key",
		BaseURL:            alibabaconfig.CNBaseURL,
		BaseURLEnv:         alibabaconfig.DashScopeCNBaseURLEnv,
		ModelsURL:          alibabaconfig.CNModelsURL,
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{alibabaconfig.DashScopeAPIKeyEnv},
		Aliases:            []string{"dashscope-cn", "alibaba-cloud-cn"},
		VisionToolMessages: true,
		CacheCeiling:       transportconfig.CacheShort,
	}, {
		Name:               alibabaconfig.TokenPlanName,
		Shape:              Shape,
		DisplayName:        alibabaconfig.TokenPlanTitle,
		ModelsDevID:        alibabaconfig.TokenPlanName,
		Description:        "Alibaba Cloud Token Plan models using a plan API key",
		SignupURL:          "https://help.aliyun.com/zh/model-studio/",
		BaseURL:            alibabaconfig.TokenPlanBaseURL,
		BaseURLEnv:         alibabaconfig.TokenPlanBaseURLEnv,
		ModelsURL:          alibabaconfig.TokenPlanModelsURL,
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{alibabaconfig.TokenPlanAPIKeyEnv},
		Aliases:            []string{"dashscope-token-plan"},
		VisionToolMessages: true,
		CacheCeiling:       transportconfig.CacheShort,
	}, {
		Name:               alibabaconfig.TokenPlanCNName,
		Shape:              Shape,
		DisplayName:        alibabaconfig.TokenPlanCNTitle,
		ModelsDevID:        alibabaconfig.TokenPlanCNName,
		Description:        "Alibaba Cloud Token Plan models using a plan API key",
		SignupURL:          "https://help.aliyun.com/zh/model-studio/",
		BaseURL:            alibabaconfig.TokenPlanCNBaseURL,
		BaseURLEnv:         alibabaconfig.TokenPlanCNBaseURLEnv,
		ModelsURL:          alibabaconfig.TokenPlanCNModelsURL,
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{alibabaconfig.TokenPlanCNAPIKeyEnv, alibabaconfig.TokenPlanAPIKeyEnv},
		Aliases:            []string{"dashscope-token-plan-cn"},
		VisionToolMessages: true,
		CacheCeiling:       transportconfig.CacheShort,
	}}
}

// wording declares the error text Model Studio's servers send: its input and output guardrail refusals, the length cap on an inline image
// string, and its input length range.
var wording = []provider.Wording{
	{Reason: provider.ReasonContentPolicy, Phrases: []string{"data may contain inappropriate content", "data_inspection_failed"}},
	{Reason: provider.ReasonImageTooLarge, Phrases: []string{"streamreadconstraints.getmaxstringlength"}},
	{Reason: provider.ReasonContextOverflow, Phrases: []string{"range of input length should be"}},
}
