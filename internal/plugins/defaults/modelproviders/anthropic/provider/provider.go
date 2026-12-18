package provider

import (
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/config"
	anthropicconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/anthropic/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

type specs struct{}

// endpoints declares the API host, and any address whose path ends in /anthropic or /anthropic/v1, as Messages addresses. They are
// built on first use.
var endpoints = sync.OnceValue(func() []provider.Endpoint {
	return []provider.Endpoint{{Hosts: []string{httpx.BaseHost(anthropicconfig.BaseURL)}, Mode: provider.ModeAnthropicMessages},
		{Paths: []string{"/anthropic", "/anthropic/v1"}, Mode: provider.ModeAnthropicMessages}}
})

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := anthropicconfig.BaseURL
	return []provider.Spec{{
		Name:               anthropicconfig.Name,
		Wording:            wording,
		Rank:               1,
		SignIn:             true,
		SignInKey:          oauthToken,
		DisplayName:        anthropicconfig.Title,
		Description:        "Anthropic models via API key or Claude subscription",
		BaseURL:            base,
		BaseURLEnv:         anthropicconfig.BaseURLEnv,
		ModelsURL:          provider.ModelsURL(base + "/v1"),
		Mode:               provider.ModeAnthropicMessages,
		Endpoints:          endpoints(),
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
			{Key: anthropicconfig.RefreshToken, Title: "Refresh token", About: "OAuth refresh token for automatic renewal.", Default: "", Secret: true,
				Internal: true},
			{Key: anthropicconfig.TokenExpires, Title: "Sign-in expiry", About: "Sign-in token expiration timestamp.", Help: "Expiration time in Unix milliseconds.", Default: 0,
				Internal: true},
		},
	}}
}

// resolve disables tool caching and token counting for non-Anthropic base URLs, as proxies may reject them.
func resolve(spec provider.Spec, _ config.View) provider.Spec {
	if base := strings.TrimSpace(spec.BaseURL); base != "" && httpx.BaseHost(base) != httpx.BaseHost(anthropicconfig.BaseURL) {
		spec.ToolCache, spec.MessagesCounts = false, false
	}
	return spec
}

// wording declares the error text Anthropic's servers send: the spent extra-usage bucket, which also comes with content filter refusals,
// and the image dimension cap.
var wording = []provider.Wording{{Reason: provider.ReasonBilling, Phrases: []string{"out of extra usage"}, Unverified: true},
	{Reason: provider.ReasonImageTooLarge, Phrases: []string{"max allowed size: 8000"}}}
