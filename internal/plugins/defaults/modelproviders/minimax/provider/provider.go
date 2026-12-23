package provider

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	minimaxconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/minimax/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:               minimaxconfig.GlobalName,
		Wording:            wording,
		Shape:              shape,
		Carriers:           []string{"reasoning_content", "reasoning_details"},
		DisplayName:        minimaxconfig.GlobalTitle,
		BaseURL:            minimaxconfig.GlobalBaseURL,
		BaseURLEnv:         minimaxconfig.GlobalBaseURLEnv,
		ModelsURL:          minimaxconfig.GlobalModelsURL,
		Mode:               provider.ModeAnthropicMessages,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{minimaxconfig.GlobalAPIKeyEnv},
		Aliases:            []string{"mini-max"},
		VisionToolMessages: true,
		ForwardMaxTokens:   true,
		ModelsDevID:        "minimax",
		MetadataHostnames:  []string{"api.minimax"},
		MessagesBasicBetas: true,
	}, {
		Name:               minimaxconfig.CNName,
		Shape:              shape,
		Carriers:           []string{"reasoning_content", "reasoning_details"},
		DisplayName:        minimaxconfig.CNTitle,
		BaseURL:            minimaxconfig.CNBaseURL,
		BaseURLEnv:         minimaxconfig.CNBaseURLEnv,
		ModelsURL:          minimaxconfig.CNModelsURL,
		Mode:               provider.ModeAnthropicMessages,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{minimaxconfig.CNAPIKeyEnv},
		Aliases:            []string{"minimax-china", "minimax_cn"},
		VisionToolMessages: true,
		ForwardMaxTokens:   true,
		ModelsDevID:        "minimax-cn",
		MessagesBasicBetas: true,
	}, {
		Name:               minimaxconfig.OAuthName,
		SignIn:             true,
		Shape:              shape,
		Carriers:           []string{"reasoning_content", "reasoning_details"},
		DisplayName:        minimaxconfig.OAuthTitle,
		Description:        "MiniMax models via your MiniMax account",
		SignupURL:          "https://api.minimax.io/",
		BaseURL:            minimaxconfig.OAuthBaseURL,
		ModelsURL:          minimaxconfig.OAuthModelsURL,
		Mode:               provider.ModeAnthropicMessages,
		Auth:               provider.AuthOAuth,
		Aliases:            []string{"minimax_oauth", "minimax-portal", "minimax-global", "minimax-oauth-io"},
		VisionToolMessages: true,
		ForwardMaxTokens:   true,
		ModelsDevID:        "minimax",
		MessagesBasicBetas: true,
		Extra:              map[string]any{"region": "global", "cn_portal_base_url": minimaxconfig.OAuthCNPortal, "cn_inference_base_url": minimaxconfig.OAuthCNBaseURL},
		Account: []config.Setting{
			{Key: minimaxconfig.AccessToken, Title: "Access token", About: "Your MiniMax sign-in token.", Default: "", Secret: true, Internal: true},
			{Key: minimaxconfig.RefreshToken, Title: "Refresh token", About: "Token used to refresh the sign-in before it expires.", Default: "", Secret: true,
				Internal: true},
			{Key: minimaxconfig.Expiry, Title: "Sign-in expiry", About: "When the access token expires.", Help: "Expiration timestamp in Unix milliseconds.", Default: 0,
				Internal: true},
			{Key: minimaxconfig.Portal, Title: "Portal", About: "OAuth portal URL used for sign-in and token refresh.", Default: "", Internal: true},
			{Key: minimaxconfig.Client, Title: "Client", About: "Client ID used for the sign-in.", Default: "", Internal: true},
			{Key: minimaxconfig.Region, Title: "Region", About: "MiniMax account region, global or cn.", Default: "", Internal: true},
			{Key: minimaxconfig.Endpoint, Title: "Model address", About: "Base API URL for the account region.", Default: "", Internal: true},
		},
	}}
}

// wording declares the error text MiniMax's servers send: its sensitive-content refusal and its media size limit.
var wording = []provider.Wording{{Reason: provider.ReasonContentPolicy, Phrases: []string{"new_sensitive"}},
	{Reason: provider.ReasonImageTooLarge, Phrases: []string{"media exceeds", "media too large"}}}
