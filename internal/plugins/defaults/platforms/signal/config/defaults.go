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
		{Key: Account, Title: "Account", About: "The phone number of the Signal account that answers.",
			Help: "With a plus sign and the country code, such as +15551234567. Register or link it with signal-cli first.", Default: "",
			Starts: []string{"+"}, Env: []string{"SIGNAL_ACCOUNT"}},
		{Key: HTTPURL, Title: "Address", About: "The address that signal-cli serves at.",
			Help:    "Start it with signal-cli daemon and the http option, which serves at 127.0.0.1:8080 unless told otherwise.",
			Default: DefaultURL, Starts: []string{"http://", "https://"}, Env: []string{"SIGNAL_HTTP_URL"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "Signal", gatewayconfig.Has{Reactions: true, Quotes: true,
		Tier: gatewayconfig.TierLow})...)
	settings = append(settings, config.Setting{Key: IgnoreStories, Title: "Skip stories", About: "Leave the stories that people post unread.",
		Default: true, Env: []string{"SIGNAL_IGNORE_STORIES"}, Advanced: true})
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Signal",
		About:    "A Signal account kept by signal-cli",
		Order:    50,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
