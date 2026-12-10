package provider

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	xaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xai/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := xaiconfig.BaseURL
	return []provider.Spec{{
		Name:               xaiconfig.Name,
		Rank:               6,
		SignIn:             true,
		ReservedTools:      []string{"tool_search"},
		RejectionHint:      rejectionHint,
		Classify:           refusal,
		CacheSlot:          "x-grok-conv-id",
		CipherChars:        1.6,
		ResponsesIssuer:    "xai_responses",
		DisplayName:        xaiconfig.Title,
		Description:        "xAI's models, with an API key or your Grok account",
		BaseURL:            base,
		BaseURLEnv:         xaiconfig.BaseURLEnv,
		ModelsURL:          provider.ModelsURL(base),
		Mode:               provider.ModeCodexResponses,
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
			{Key: xaiconfig.RefreshToken, Title: "Refresh token", About: "Your token that renews the sign-in before it expires.", Default: "", Secret: true, Internal: true},
			{Key: xaiconfig.IDToken, Title: "ID token", About: "Token with the signed-in identity.", Default: "", Secret: true, Internal: true},
			{Key: xaiconfig.TokenEndpoint, Title: "Renewal address", About: "Address for sign-in renewals.", Default: "", Internal: true},
			{Key: xaiconfig.LastRefresh, Title: "Last renewed", About: "When the sign-in tokens were last renewed.", Default: "", Internal: true},
		},
	}}
}
