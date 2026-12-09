package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access Teams has: group chats and channels with threads, names people call the bot by, and the ids an organisation gives
// its people
var Shape = access.Shape{Env: "TEAMS", Groups: true, Mentions: true, ID: "a user's organization object ID"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: ClientID, Title: "App ID", About: "Microsoft application ID for this bot.",
			Help: "Find it on the app registration's Overview page in Azure.", Default: "", Env: []string{"TEAMS_CLIENT_ID"}},
		{Key: ClientSecret, Title: "Client secret", About: "Client secret for the app registration.",
			Help: "Create a secret under Certificates and secrets. Copy the secret value, not its ID.", Default: "", Secret: true,
			Env: []string{"TEAMS_CLIENT_SECRET"}},
		{Key: TenantID, Title: "Tenant ID", About: "Tenant ID for the organization that owns the bot.",
			Help: "Leave empty for a bot registered for all organizations.", Default: "", Empty: true,
			Env: []string{"TEAMS_TENANT_ID"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "Teams", gatewayconfig.Has{})...)
	settings = append(settings,
		config.Setting{Key: WebhookListen, Title: "Webhook listener", About: "Local address and port for Teams webhook requests.",
			Help:    "Forward the bot's public Messaging endpoint here through a tunnel or proxy. Leave empty to use /api/platforms/teams/events on the built-in API.",
			Default: "127.0.0.1:3978", Empty: true, Env: []string{"TEAMS_WEBHOOK_LISTEN"}, Advanced: true},
		config.Setting{Key: WebhookPath, Title: "Webhook path", About: "Path for incoming Teams webhook requests.",
			Default: "/api/messages", Starts: []string{"/"}, Env: []string{"TEAMS_WEBHOOK_PATH"}, Advanced: true},
		config.Setting{Key: ServiceURL, Title: "Service address", About: "Service URL for sending messages to new chats.",
			Help: "Replies to existing chats use the service URL from their incoming messages.", Default: DefaultServiceURL,
			Starts: []string{"http://", "https://"}, Env: []string{"TEAMS_SERVICE_URL"}, Advanced: true},
		config.Setting{Key: LoginURL, Title: "Sign-in address", About: "Microsoft sign-in URL.",
			Default: DefaultLoginURL, Starts: []string{"http://", "https://"}, Env: []string{"TEAMS_LOGIN_URL"}, Advanced: true},
		config.Setting{Key: KeysURL, Title: "Keys address", About: "URL for the keys used to verify Teams requests.",
			Default: DefaultKeysURL, Starts: []string{"http://", "https://"}, Env: []string{"TEAMS_KEYS_URL"}, Advanced: true},
		config.Setting{Key: GraphURL, Title: "Files address", About: "Graph API URL for uploading files to channel folders.",
			Default: DefaultGraphURL, Starts: []string{"http://", "https://"}, Env: []string{"TEAMS_GRAPH_URL"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Teams",
		About:    "Your Microsoft Teams bot",
		Order:    90,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape))),
	}})
}
