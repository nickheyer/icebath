package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access Teams has: group chats and channels with threads, names people call the bot by, and the ids an organisation gives
// its people
var Shape = access.Shape{Env: "TEAMS", Groups: true, Mentions: true, ID: "the object id your organisation gives a person"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: ClientID, Title: "App id", About: "The app id that the bot is registered with at Microsoft.",
			Help: "It is on the Overview page of the app registration in the Azure portal.", Default: "", Env: []string{"TEAMS_CLIENT_ID"}},
		{Key: ClientSecret, Title: "Client secret", About: "A client secret of the app registration.",
			Help: "Make one under Certificates and secrets, and copy its value rather than its id.", Default: "", Secret: true,
			Env: []string{"TEAMS_CLIENT_SECRET"}},
		{Key: TenantID, Title: "Organisation", About: "The tenant id of the organisation that the bot is registered in.",
			Help: "Leave it out for a bot registered for every organisation.", Default: "", Zero: "Every organisation",
			Env: []string{"TEAMS_TENANT_ID"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "Teams", gatewayconfig.Has{})...)
	settings = append(settings,
		config.Setting{Key: WebhookListen, Title: "Webhook port", About: "The address and port of this computer that takes Teams' posts.",
			Help: "A tunnel or a proxy forwards the public address that Messaging endpoint of the bot names to this one. With none, the " +
				"API takes the posts at /api/platforms/teams/events.",
			Default: "127.0.0.1:3978", Zero: "None", Env: []string{"TEAMS_WEBHOOK_LISTEN"}, Advanced: true},
		config.Setting{Key: WebhookPath, Title: "Webhook path", About: "The path of the address that Teams posts to.",
			Default: "/api/messages", Starts: []string{"/"}, Env: []string{"TEAMS_WEBHOOK_PATH"}, Advanced: true},
		config.Setting{Key: ServiceURL, Title: "Service address", About: "The address that chats not heard from yet are written through.",
			Help: "A chat that wrote to the bot is answered through the address its messages came from.", Default: DefaultServiceURL,
			Starts: []string{"http://", "https://"}, Env: []string{"TEAMS_SERVICE_URL"}, Advanced: true},
		config.Setting{Key: LoginURL, Title: "Sign-in address", About: "The address that the bot signs in with Microsoft at.",
			Default: DefaultLoginURL, Starts: []string{"http://", "https://"}, Env: []string{"TEAMS_LOGIN_URL"}, Advanced: true},
		config.Setting{Key: KeysURL, Title: "Keys address", About: "The address of the keys that Teams signs its posts with.",
			Default: DefaultKeysURL, Starts: []string{"http://", "https://"}, Env: []string{"TEAMS_KEYS_URL"}, Advanced: true},
		config.Setting{Key: GraphURL, Title: "Files address", About: "The address that files are put into the folders of channels through.",
			Default: DefaultGraphURL, Starts: []string{"http://", "https://"}, Env: []string{"TEAMS_GRAPH_URL"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Teams",
		About:    "A bot of yours in Microsoft Teams",
		Order:    90,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
