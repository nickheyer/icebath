package provider

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	openaicodexconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openaicodex/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := openaicodexconfig.BaseURL
	return []provider.Spec{{
		Name:               openaicodexconfig.Name,
		SignIn:             true,
		DisplayName:        openaicodexconfig.Title,
		Rank:               1,
		Description:        "OpenAI's models through your ChatGPT plan, with no API key",
		BaseURL:            base,
		BaseURLEnv:         openaicodexconfig.BaseURLEnv,
		ModelsURL:          provider.ModelsURL(base),
		Mode:               provider.ModeCodexResponses,
		Auth:               provider.AuthOAuth,
		Aliases:            []string{"codex", "openai_codex", "chatgpt", "chatgpt-codex"},
		VisionToolMessages: true,
		ModelsDevID:        "openai",
		Encoding:           "o200k_base",
		Included:           true,
		AccountUsage:       accountUsage,
		ResetUsage:         resetUsage,
		ResponsesIssuer:    "codex_backend",
		ReservedTools:      []string{"tool_search"},
		RequestHeaders:     identity,
		Finish:             finish,
		Adjust:             largerWindow,
		Settings: []config.Setting{
			{Key: openaicodexconfig.LoginFlow, Title: "Sign-in method", About: "How you sign in to ChatGPT for Codex.", Default: openaicodexconfig.DeviceCode,
				Options: config.Options(config.Option{Value: openaicodexconfig.DeviceCode, Title: "Device code", About: "Enter a code on another device"},
					config.Option{Value: openaicodexconfig.Browser, Title: "Browser", About: "Sign in through a browser window on this computer"})},
			{Key: openaicodexconfig.Daybreak, Title: "Security research access", About: "Ask Codex for security research access in your own sessions.",
				Help: "Only sessions in your own terminal ask, and only on a Codex plan that offers this access.", Default: false},
			{Key: openaicodexconfig.LargerWindow, Title: "Larger context window", About: "Use the larger context window on models that offer one.",
				Help: "Sessions on those models are summarized later. Other models keep their usual window.", Default: false},
			{Key: openaicodexconfig.RefreshTimeout, Title: "Renewal time limit", About: "Time limit for a sign-in renewal.", Default: 20 * time.Second,
				Min: config.Bound(5 * time.Second), Env: []string{openaicodexconfig.RefreshTimeoutEnv}, Advanced: true},
		},
		Account: []config.Setting{
			{Key: openaicodexconfig.AccessToken, Title: "Access token", About: "Your ChatGPT sign-in token.", Default: "", Secret: true, Internal: true},
			{Key: openaicodexconfig.RefreshToken, Title: "Refresh token", About: "Your token that renews the sign-in before it expires.", Default: "", Secret: true,
				Internal: true},
			{Key: openaicodexconfig.LastRefresh, Title: "Last renewed", About: "When the sign-in tokens were last renewed.", Default: "", Internal: true},
		},
	}}
}

// largerWindow gives a model the larger context window its listing states when the provider's Larger context window setting is on.
func largerWindow(settings config.View, facts *provider.Facts) {
	if settings.GetBool(openaicodexconfig.LargerWindow) && facts.Largest > facts.Window {
		facts.Window = facts.Largest
	}
}
