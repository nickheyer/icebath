package provider

import (
	alibabacodingplanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibabacodingplan/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:               alibabacodingplanconfig.IntlName,
		Shape:              shape,
		DisplayName:        alibabacodingplanconfig.IntlTitle,
		ModelsDevID:        alibabacodingplanconfig.IntlName,
		Description:        "Alibaba Cloud Coding Plan models using a plan API key",
		SignupURL:          "https://help.aliyun.com/zh/model-studio/",
		BaseURL:            alibabacodingplanconfig.IntlBaseURL,
		BaseURLEnv:         alibabacodingplanconfig.CodingPlanBaseURLEnv,
		ModelsURL:          alibabacodingplanconfig.IntlModelsURL,
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{alibabacodingplanconfig.CodingPlanAPIKeyEnv, alibabacodingplanconfig.DashScopeAPIKeyEnv},
		Aliases:            []string{"alibaba_coding", "alibaba-coding", "dashscope-coding", "alibaba_coding_plan"},
		VisionToolMessages: true,
		CacheCeiling:       transportconfig.CacheShort,
	}, {
		Name:               alibabacodingplanconfig.CNName,
		Shape:              shape,
		DisplayName:        alibabacodingplanconfig.CNTitle,
		ModelsDevID:        alibabacodingplanconfig.CNName,
		Description:        "Alibaba Cloud Coding Plan models using a plan API key",
		SignupURL:          "https://help.aliyun.com/zh/model-studio/",
		BaseURL:            alibabacodingplanconfig.CNBaseURL,
		BaseURLEnv:         alibabacodingplanconfig.CodingPlanCNBaseURLEnv,
		ModelsURL:          alibabacodingplanconfig.CNModelsURL,
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{alibabacodingplanconfig.CodingPlanCNAPIKeyEnv, alibabacodingplanconfig.CodingPlanAPIKeyEnv, alibabacodingplanconfig.DashScopeAPIKeyEnv},
		Aliases:            []string{"alibaba-coding-cn", "dashscope-coding-cn"},
		VisionToolMessages: true,
		CacheCeiling:       transportconfig.CacheShort,
	}}
}
