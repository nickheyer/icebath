package provider

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	qwenoauthconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/qwenoauth/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := qwenoauthconfig.BaseURL
	return []provider.Spec{{
		Name:               qwenoauthconfig.Name,
		SignIn:             true,
		Messages:           messages,
		ExtraBody:          extraBody,
		Shape:              shape,
		RequestHeaders:     headers,
		DisplayName:        qwenoauthconfig.Title,
		Description:        "Models through your Qwen account, with no API key",
		BaseURL:            base,
		BaseURLEnv:         qwenoauthconfig.BaseURLEnv,
		ModelsURL:          provider.ModelsURL(base),
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthOAuth,
		KeyEnv:             []string{qwenoauthconfig.APIKeyEnv},
		Aliases:            []string{"qwen", "qwen-portal", "qwen-cli"},
		VisionToolMessages: true,
		CacheCeiling:       transportconfig.CacheShort,
		DefaultMaxTokens:   65536,
		ModelsDevID:        "alibaba",
		Account: []config.Setting{
			{Key: qwenoauthconfig.AccessToken, Title: "Access token", About: "Your Qwen sign-in token.", Default: "", Secret: true, Internal: true},
			{Key: qwenoauthconfig.RefreshToken, Title: "Refresh token", About: "Your token that renews the sign-in before it expires.", Default: "", Secret: true,
				Internal: true},
			{Key: qwenoauthconfig.ResourceURL, Title: "Resource", About: "The sign-in's host.", Default: "", Internal: true},
			{Key: qwenoauthconfig.Expiry, Title: "Sign-in expiry", About: "When the access token expires.", Help: "A time in Unix milliseconds.", Default: 0,
				Internal: true},
		},
	}}
}
