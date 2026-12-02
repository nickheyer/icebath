package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access QQ has: groups and channels, where the bot is sent what names it, and the ids QQ gives each person per bot
var Shape = access.Shape{Env: "QQ", Groups: true, Mentions: true, ID: "the open id QQ gives a person for this bot"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: AppID, Title: "App id", About: "The app id of your QQ bot.",
			Help: "Leave it and the secret out to make a bot here: icebath then shows an address whose code you scan with QQ.", Default: "",
			Zero: "Made here", Env: []string{"QQ_APP_ID"}},
		{Key: ClientSecret, Title: "Client secret", About: "The secret of the bot's app.", Default: "", Secret: true, Zero: "Made here",
			Env: []string{"QQ_CLIENT_SECRET"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "QQ", gatewayconfig.Has{Reactions: true, Off: true, Quotes: true})...)
	settings = append(settings,
		config.Setting{Key: Markdown, Title: "Markdown", About: "Write replies as Markdown, which QQ grants bots one by one.",
			Help: "A bot that may not write Markdown has its replies sent as plain text, whatever this says.", Default: true,
			Env: []string{"QQ_MARKDOWN"}},
		config.Setting{Key: Sandbox, Title: "Sandbox", About: "Use the servers that QQ keeps for trying a bot out.", Default: false,
			Env: []string{"QQ_SANDBOX"}, Advanced: true},
		config.Setting{Key: APIURL, Title: "Address", About: "The address of QQ's API.", Default: DefaultAPIURL,
			Starts: []string{"http://", "https://"}, Env: []string{"QQ_API_URL"}, Advanced: true},
		config.Setting{Key: SandboxURL, Title: "Sandbox address", About: "The address of the servers for trying a bot out.",
			Default: DefaultSandboxURL, Starts: []string{"http://", "https://"}, Env: []string{"QQ_SANDBOX_URL"}, Advanced: true},
		config.Setting{Key: TokenURL, Title: "Sign-in address", About: "The address that the bot signs in at.", Default: DefaultTokenURL,
			Starts: []string{"http://", "https://"}, Env: []string{"QQ_TOKEN_URL"}, Advanced: true},
		config.Setting{Key: PortalURL, Title: "Portal address", About: "The address that a bot is made at by a scanned code.",
			Default: DefaultPortalURL, Starts: []string{"http://", "https://"}, Env: []string{"QQ_PORTAL_URL"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "QQ",
		About:    "A bot of yours on QQ",
		Order:    170,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
