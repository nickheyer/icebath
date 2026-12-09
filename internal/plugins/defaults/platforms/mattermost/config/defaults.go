package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access Mattermost has: channels with threads, names people call the bot by, and other bots
var Shape = access.Shape{Env: "MATTERMOST", Groups: true, Mentions: true, Bots: true, ID: "a user ID, username, or email address"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: URL, Title: "Server", About: "Mattermost server URL.", Default: "", Starts: []string{"http://", "https://"},
			Env: []string{"MATTERMOST_URL"}},
		{Key: Token, Title: "Token", About: "Bot account access token.",
			Help: "Create an account under Integrations, Bot Accounts, and copy its token.", Default: "", Secret: true,
			Env: []string{"MATTERMOST_TOKEN"}},
		{Key: PublicURL, Title: "Public address", About: "URL where Mattermost can reach icebath.",
			Help: "Required for slash commands and buttons. For local network access, add this address to the server's allowed untrusted internal connections.", Default: "", Empty: true,
			Starts: []string{"http://", "https://"}, Env: []string{"MATTERMOST_PUBLIC_URL"}},
	}
	// What the agent's chats show of a reply as it runs is the middle tier, but for what the agent writes on the way to its answer, which
	// a Mattermost chat sees only where the profile turns it on
	settings = append(settings, gatewayconfig.Common(Name, "Mattermost", gatewayconfig.Has{Reactions: true, Threads: true, Private: true,
		Tier: gatewayconfig.TierMedium, Display: map[string]any{gatewayconfig.LeafInterim: false}})...)
	settings = append(settings,
		config.Setting{Key: ActionsListen, Title: "Actions listener",
			About: "Local address and port for Mattermost actions.",
			Help:  "Leave empty to use /p/<profile>/api/platforms/mattermost/events on the built-in API. Set Public address to the API URL.", Default: "", Empty: true, Env: []string{"MATTERMOST_ACTIONS_LISTEN"}, Advanced: true},
		config.Setting{Key: ActionsPath, Title: "Actions path", About: "Path for incoming Mattermost actions.",
			Default: DefaultActionsPath, Starts: []string{"/"}, Env: []string{"MATTERMOST_ACTIONS_PATH"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Mattermost",
		About:    "Your Mattermost bot",
		Order:    60,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape))),
	}})
}
