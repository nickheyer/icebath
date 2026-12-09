package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access Google Chat has: spaces with threads, names people call the app by, and people known by their addresses
var Shape = access.Shape{Env: "GOOGLE_CHAT", Groups: true, Mentions: true, ID: "an email address or a user ID such as users/123"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: ServiceAccount, Title: "Service account", About: "Service account key for the Chat app.",
			Help: "Paste the key JSON or enter the path to its file.", Default: "", Secret: true,
			Env: []string{"GOOGLE_CHAT_SERVICE_ACCOUNT_JSON", "GOOGLE_APPLICATION_CREDENTIALS"}},
		{Key: Subscription, Title: "Subscription", About: "Pub/Sub subscription for incoming chat messages.",
			Help: "Enter the full name, such as projects/my-project/subscriptions/my-subscription, or a short name with Project set.", Default: "",
			Env: []string{"GOOGLE_CHAT_SUBSCRIPTION_NAME", "GOOGLE_CHAT_SUBSCRIPTION"}},
		{Key: Project, Title: "Project", About: "Google Cloud project containing the subscription.",
			Help: "Leave empty to use the service account's project.", Default: "", Empty: true,
			Env: []string{ProjectEnv, CloudProjectEnv}},
	}
	// Google Chat shows no sign of writing of its own, so a message of these words stands for one until the reply takes its place
	settings = append(settings, gatewayconfig.Common(Name, "Google Chat", gatewayconfig.Has{Words: true,
		Display: map[string]any{gatewayconfig.LeafTypingText: ThinkingWords}})...)
	settings = append(settings,
		config.Setting{Key: ClientID, Title: "OAuth client ID", About: "OAuth client ID for authorizing file uploads.",
			Help: "Create a Desktop app client in Google Cloud. Each user must run /setup-files to authorize uploads on their behalf.", Default: "",
			Env: []string{"GOOGLE_CHAT_OAUTH_CLIENT_ID"}},
		config.Setting{Key: ClientSecret, Title: "OAuth client secret", About: "OAuth client secret.", Default: "", Secret: true,
			Env: []string{"GOOGLE_CHAT_OAUTH_CLIENT_SECRET"}},
		config.Setting{Key: EventsAudience, Title: "Event audience", About: "Expected audience for HTTP events.",
			Help: "Use the endpoint URL or project number, matching the Chat app's HTTP endpoint configuration.", Default: "", Empty: true, Env: []string{"GOOGLE_CHAT_HTTP_EVENTS_AUDIENCE"},
			Advanced: true},
		config.Setting{Key: EventsListen, Title: "Webhook listener", About: "Local address and port for Google Chat webhook requests.",
			Help:    "Forward requests from a public HTTPS URL through a tunnel or proxy. Leave empty to use /api/platforms/googlechat/events on the built-in API.",
			Default: "127.0.0.1:8649", Empty: true, Env: []string{"GOOGLE_CHAT_HTTP_EVENTS_LISTEN"}, Advanced: true},
		config.Setting{Key: EventsPath, Title: "Webhook path", About: "Path for incoming Google Chat webhook requests.",
			Default: "/googlechat/events", Starts: []string{"/"}, Env: []string{"GOOGLE_CHAT_HTTP_EVENTS_PATH"}, Advanced: true},
		config.Setting{Key: EventsSigner, Title: "Event signer", About: "Service account expected to sign incoming events.",
			Default: DefaultSigner, Env: []string{"GOOGLE_CHAT_HTTP_EVENTS_SERVICE_ACCOUNT_EMAIL"}, Advanced: true},
		config.Setting{Key: APIURL, Title: "Address", About: "Google Chat API base URL.", Default: DefaultAPIURL,
			Starts: []string{"http://", "https://"}, Env: []string{"GOOGLE_CHAT_API_URL"}, Advanced: true},
		config.Setting{Key: PubSubURL, Title: "Pub/Sub URL", About: "Pub/Sub API URL for reading the subscription.",
			Default: DefaultPubSubURL, Starts: []string{"http://", "https://"}, Env: []string{"GOOGLE_CHAT_PUBSUB_URL"}, Advanced: true},
		config.Setting{Key: KeysURL, Title: "Keys address", About: "URL for the keys used to verify Google events.",
			Default: DefaultKeysURL, Starts: []string{"http://", "https://"}, Env: []string{"GOOGLE_CHAT_KEYS_URL"}, Advanced: true},
		config.Setting{Key: AuthURL, Title: "Sign-in address", About: "Google OAuth authorization URL.",
			Default: DefaultAuthURL, Starts: []string{"http://", "https://"}, Env: []string{"GOOGLE_CHAT_AUTH_URL"}, Advanced: true},
		config.Setting{Key: TokenURL, Title: "Token address", About: "Google OAuth token URL.",
			Default: DefaultTokenURL, Starts: []string{"http://", "https://"}, Env: []string{"GOOGLE_CHAT_TOKEN_URL"}, Advanced: true},
	)
	// Google Cloud's project stays open to commands, and Google Chat's terminal facet keeps its own project variable from them
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Google Chat",
		About:    "Your Google Workspace Chat app",
		Order:    95,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape)), CloudProjectEnv),
	}})
}
