package provider

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	anthropicconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/anthropic/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := anthropicconfig.BaseURL
	return []provider.Spec{{
		Name:               anthropicconfig.Name,
		Rank:               1,
		SignIn:             true,
		SignInKey:          oauthToken,
		DisplayName:        anthropicconfig.Title,
		Description:        "Anthropic's models, with an API key or your subscription",
		BaseURL:            base,
		BaseURLEnv:         anthropicconfig.BaseURLEnv,
		ModelsURL:          provider.ModelsURL(base + "/v1"),
		Mode:               provider.ModeAnthropicMessages,
		Auth:               provider.AuthAPIKey,
		KeyHeader:          provider.KeyXAPIKey,
		KeyEnv:             []string{anthropicconfig.APIKeyEnv, anthropicconfig.TokenEnv, anthropicconfig.OAuthTokenEnv},
		UserEnv:            []string{anthropicconfig.OAuthTokenEnv},
		Aliases:            []string{"claude", "claude-oauth", "claude-code"},
		VisionToolMessages: true,
		ModelsDevID:        anthropicconfig.Name,
		ListPrices:         "anthropic.com",
		Billing:            []provider.Billing{{Label: "Anthropic", URL: "https://console.anthropic.com/settings/billing", Plan: "https://claude.ai/settings/usage"}},
		AccountUsage:       accountUsage,
		HeaderSources:      []provider.HeaderSource{{Variable: anthropicconfig.CustomHeadersEnv}},
		Codes:              map[string]provider.Reason{"api_error": provider.ReasonServerError, "rate_limit_error": provider.ReasonRateLimit},
		ModelLimits:        true,
		ToolCache:          true,
		MessagesCounts:     true,
		Resolve:            resolve,
		Account: []config.Setting{
			providerconfig.APIKey(),
			{Key: anthropicconfig.Token, Title: "Sign-in token", About: "Your Claude sign-in token.", Default: "", Secret: true, Internal: true},
			{Key: anthropicconfig.OAuthToken, Title: "Setup token", About: "Your token from claude setup-token.", Default: "", Secret: true, Internal: true},
			{Key: anthropicconfig.RefreshToken, Title: "Refresh token", About: "Your token that renews the sign-in before it expires.", Default: "", Secret: true,
				Internal: true},
			{Key: anthropicconfig.TokenExpires, Title: "Sign-in expiry", About: "When the sign-in token expires.", Help: "A time in Unix milliseconds.", Default: 0,
				Internal: true},
		},
	}}
}

// resolve keeps the cache markers on the tool list and the completed exchanges, and the token count, to Anthropic's own address, as a
// server in between may refuse them there
func resolve(spec provider.Spec, _ config.View) provider.Spec {
	if base := strings.TrimSpace(spec.BaseURL); base != "" && httpx.BaseHost(base) != httpx.BaseHost(anthropicconfig.BaseURL) {
		spec.ToolCache, spec.MessagesCounts = false, false
	}
	return spec
}
