package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access Mattermost has: channels with threads, names people call the bot by, and other bots
var Shape = access.Shape{Env: "MATTERMOST", Groups: true, Mentions: true, Bots: true, ID: "a user id, a user name or an email address"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: URL, Title: "Server", About: "The address of your Mattermost server.", Help: "Such as https://chat.example.com.", Default: "",
			Starts: []string{"http://", "https://"}, Env: []string{"MATTERMOST_URL"}},
		{Key: Token, Title: "Token", About: "The access token of the bot's account.",
			Help: "Make a bot account under Integrations, Bot Accounts, and copy the token that it is given.", Default: "", Secret: true,
			Env: []string{"MATTERMOST_TOKEN"}},
		{Key: PublicURL, Title: "Public address", About: "The address that your Mattermost server reaches this computer at.",
			Help: "Such as http://10.0.0.5:8649. With one, the bot has slash commands and buttons. A server that reaches it on its own " +
				"network must allow it in its untrusted internal connections.", Default: "", Zero: "None",
			Starts: []string{"http://", "https://"}, Env: []string{"MATTERMOST_PUBLIC_URL"}},
	}
	// What the agent's chats show of a reply as it runs is the middle tier, but for what the agent writes on the way to its answer, which
	// a Mattermost chat sees only where the profile turns it on
	settings = append(settings, gatewayconfig.Common(Name, "Mattermost", gatewayconfig.Has{Reactions: true, Threads: true, Private: true,
		Tier: gatewayconfig.TierMedium, Display: map[string]any{gatewayconfig.LeafInterim: false}})...)
	settings = append(settings,
		config.Setting{Key: ActionsListen, Title: "Actions port",
			About: "The address and port of this computer that takes the posts of the server.",
			Help: "With none, the API of icebath takes them at /p/<profile>/api/platforms/mattermost/events, so the public address " +
				"is the API's.", Default: "", Zero: "None", Env: []string{"MATTERMOST_ACTIONS_LISTEN"}, Advanced: true},
		config.Setting{Key: ActionsPath, Title: "Actions path", About: "The path of the address that the server posts to.",
			Default: DefaultActionsPath, Starts: []string{"/"}, Env: []string{"MATTERMOST_ACTIONS_PATH"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Mattermost",
		About:    "A bot account on a Mattermost server",
		Order:    60,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
