package provider

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	alibabaconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:           alibabaconfig.Name,
		Wording:        wording,
		SignIn:         true,
		Messages:       messages,
		ExtraBody:      extraBody,
		Shape:          Shape,
		RequestHeaders: headers,
		Route:          routeHook,
		DisplayName:    alibabaconfig.Title,
		Description:    "Alibaba Cloud Model Studio, Coding Plan, and Qwen sign-in",
		SignupURL:      "https://help.aliyun.com/zh/model-studio/",
		BaseURL:        alibabaconfig.IntlBaseURL,
		BaseURLEnv:     alibabaconfig.DashScopeBaseURLEnv,
		ModelsURL:      alibabaconfig.IntlModelsURL,
		Mode:           provider.ModeChatCompletions,
		Auth:           provider.AuthAPIKey,
		KeyEnv: []string{
			alibabaconfig.DashScopeAPIKeyEnv,
			alibabaconfig.CodingPlanAPIKeyEnv,
			alibabaconfig.CodingPlanCNAPIKeyEnv,
			alibabaconfig.TokenPlanAPIKeyEnv,
			alibabaconfig.TokenPlanCNAPIKeyEnv,
			alibabaconfig.QwenAPIKeyEnv,
		},
		Aliases:            []string{"dashscope", "alibaba-cloud", "aliyun"},
		VisionToolMessages: true,
		CacheCeiling:       transportconfig.CacheShort,
		ModelsDevID:        alibabaconfig.Name,
		MetadataHostnames: []string{
			"dashscope.aliyuncs.com",
			"dashscope-intl.aliyuncs.com",
			"coding.dashscope.aliyuncs.com",
			"coding-intl.dashscope.aliyuncs.com",
			"token-plan.ap-southeast-1.maas.aliyuncs.com",
			"token-plan.cn-beijing.maas.aliyuncs.com",
			"portal.qwen.ai",
		},
		Account: []config.Setting{
			providerconfig.APIKey(),
			{Key: alibabaconfig.AccountType, Title: "Account type", About: "Alibaba Cloud service plan for this account.",
				Help: "Choose DashScope for standard API keys, Coding Plan, or Token Plan.", Default: alibabaconfig.TypeAPIKey,
				Options: config.Options(
					config.Option{Value: alibabaconfig.TypeAPIKey, Title: "DashScope", About: "Standard Model Studio API key"},
					config.Option{Value: alibabaconfig.TypeCodingPlan, Title: "Coding Plan", About: "Alibaba Cloud Coding Plan API key"},
					config.Option{Value: alibabaconfig.TypeTokenPlan, Title: "Token Plan", About: "Alibaba Cloud Token Plan API key"})},
			{Key: alibabaconfig.Region, Title: "Region", About: "Alibaba Cloud region for this account.",
				Help: "Choose International or China to select the API address.", Default: alibabaconfig.RegionIntl,
				Options: config.Options(
					config.Option{Value: alibabaconfig.RegionIntl, Title: "International", About: "Singapore and global servers"},
					config.Option{Value: alibabaconfig.RegionCN, Title: "China", About: "Mainland China servers"})},
			{Key: alibabaconfig.AccessToken, Title: "Access token", About: "Your Qwen sign-in token.", Default: "", Secret: true, Internal: true},
			{Key: alibabaconfig.RefreshToken, Title: "Refresh token", About: "Token used to refresh the sign-in before expiration.", Default: "", Secret: true,
				Internal: true},
			{Key: alibabaconfig.ResourceURL, Title: "Resource", About: "Host URL associated with the sign-in.", Default: "", Internal: true},
			{Key: alibabaconfig.Expiry, Title: "Sign-in expiry", About: "Access token expiration time.", Help: "Timestamp in Unix milliseconds.", Default: 0,
				Internal: true},
		},
	}}
}

func routeHook(route provider.Route, _ config.View) provider.Route {
	if route.Auth == provider.AuthOAuth {
		if !route.Address.Set && (route.BaseURL == "" || route.BaseURL == alibabaconfig.IntlBaseURL) {
			route.BaseURL = alibabaconfig.OAuthBaseURL
			route.Address = provider.Written{As: route.BaseURL, Read: route.BaseURL}
		}
		if route.Resolved != nil {
			resolved := *route.Resolved
			resolved.Auth = provider.AuthOAuth
			resolved.DefaultMaxTokens = 65536
			resolved.BaseURL = route.BaseURL
			resolved.ModelsURL = provider.ModelsURL(route.BaseURL)
			route.Resolved = &resolved
		}
		return route
	}
	if route.Resolved != nil && route.BaseURL != "" {
		resolved := *route.Resolved
		resolved.BaseURL = route.BaseURL
		resolved.ModelsURL = provider.ModelsURL(route.BaseURL)
		resolved.ModelsDevID = alibabaconfig.ModelsDevID(route.BaseURL)
		route.Resolved = &resolved
	}
	return route
}

// wording declares the error text Model Studio's servers send: its input and output guardrail refusals, the length cap on an inline image
// string, and its input length range.
var wording = []provider.Wording{
	{Reason: provider.ReasonContentPolicy, Phrases: []string{"data may contain inappropriate content", "data_inspection_failed"}},
	{Reason: provider.ReasonImageTooLarge, Phrases: []string{"streamreadconstraints.getmaxstringlength"}},
	{Reason: provider.ReasonContextOverflow, Phrases: []string{"range of input length should be"}},
}
