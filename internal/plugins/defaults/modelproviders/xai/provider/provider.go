package provider

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	xaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xai/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := xaiconfig.BaseURL
	return []provider.Spec{{
		Name:               xaiconfig.Name,
		Wording:            wording,
		Rank:               6,
		SignIn:             true,
		ReservedTools:      []string{"tool_search"},
		RejectionHint:      rejectionHint,
		Classify:           refusal,
		CacheSlot:          "x-grok-conv-id",
		CipherChars:        1.6,
		ResponsesIssuer:    "xai_responses",
		DisplayName:        xaiconfig.Title,
		Description:        "xAI models via API key or Grok account",
		BaseURL:            base,
		BaseURLEnv:         xaiconfig.BaseURLEnv,
		Lending:            &provider.Lending{Domain: xaiconfig.Domain, Overrides: []string{xaiconfig.IcebathBaseURLEnv, xaiconfig.BaseURLEnv}},
		ModelsURL:          provider.ModelsURL(base),
		Mode:               provider.ModeCodexResponses,
		Endpoints:          []provider.Endpoint{{Hosts: []string{httpx.BaseHost(base)}, Mode: provider.ModeCodexResponses}},
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{xaiconfig.APIKeyEnv},
		Aliases:            []string{"x-ai", "x.ai", "xai-oauth", "x-ai-oauth", "grok"},
		Headers:            map[string]string{"User-Agent": provider.UserAgent("Icebath-Agent")},
		VisionToolMessages: true,
		ModelsDevID:        "xai",
		ListPrices:         "x.ai",
		Billing:            []provider.Billing{{Label: "xAI", URL: "https://console.x.ai/team/default/billing"}},
		Settings: []config.Setting{{
			Key: xaiconfig.RefreshTimeout, Title: "Renewal time limit", About: "Time limit for an xAI sign-in renewal.",
			Default: 20 * time.Second, Min: config.Bound(5 * time.Second), Env: []string{xaiconfig.RefreshTimeoutEnv}, Advanced: true,
		}},
		Account: []config.Setting{
			providerconfig.APIKey(),
			{Key: xaiconfig.AccessToken, Title: "Access token", About: "Your xAI sign-in token.", Default: "", Secret: true, Internal: true},
			{Key: xaiconfig.RefreshToken, Title: "Refresh token", About: "Refresh token for renewing the xAI sign-in.", Default: "", Secret: true, Internal: true},
			{Key: xaiconfig.IDToken, Title: "ID token", About: "Identity token for the signed-in account.", Default: "", Secret: true, Internal: true},
			{Key: xaiconfig.TokenEndpoint, Title: "Renewal address", About: "Address for sign-in renewals.", Default: "", Internal: true},
			{Key: xaiconfig.LastRefresh, Title: "Last renewed", About: "When the sign-in tokens were last renewed.", Default: "", Internal: true},
		},
	}}
}

// wording declares the error text xAI's servers send: the team spending limit code, image bytes it cannot decode, and an invalid key
// answered with HTTP 400.
var wording = []provider.Wording{
	{Reason: provider.ReasonBilling, Codes: []string{spendingLimit}},
	{Reason: provider.ReasonImageCorrupt, Phrases: []string{"invalid png image", "invalid jpeg image",
		"downloaded response does not contain a valid jpg, png, webp, or ico image"}},
	{Reason: provider.ReasonAuth, Phrases: []string{"incorrect api key provided"}},
}
