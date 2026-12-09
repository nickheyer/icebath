package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access Signal has: groups, names people call the account by, and phone numbers for ids
var Shape = access.Shape{Env: "SIGNAL", Groups: true, Mentions: true, ID: "a phone number with a plus sign and its country code"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: Account, Title: "Account", About: "Phone number of the Signal account to use.",
			Help: "Include + and the country code. Register or link the account with signal-cli first.", Default: "",
			Starts: []string{"+"}, Env: []string{"SIGNAL_ACCOUNT"}, Private: true},
		{Key: HTTPURL, Title: "Address", About: "signal-cli server URL.",
			Help: "Start the server with signal-cli daemon and the HTTP option.", Default: DefaultURL, Starts: []string{"http://", "https://"},
			Env: []string{"SIGNAL_HTTP_URL"}, Private: true},
	}
	settings = append(settings, gatewayconfig.Common(Name, "Signal", gatewayconfig.Has{Reactions: true, Quotes: true,
		Tier: gatewayconfig.TierLow})...)
	settings = append(settings, config.Setting{Key: IgnoreStories, Title: "Skip stories", About: "Ignore Signal stories.",
		Default: true, Env: []string{"SIGNAL_IGNORE_STORIES"}, Private: true, Advanced: true})
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Signal",
		About:    "Your Signal account through signal-cli",
		Order:    50,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape))),
	}})
}
