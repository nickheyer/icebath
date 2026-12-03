package config

import (
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access Google Chat has: spaces with threads, names people call the app by, and people known by their addresses
var Shape = access.Shape{Env: "GOOGLE_CHAT", Groups: true, Mentions: true, ID: "an email address, or an id written as users/123"}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: ServiceAccount, Title: "Service account", About: "The key of the service account that the Chat app acts as.",
			Help: "Paste the JSON that Google hands out for the key, or the path of the file it is kept in.", Default: "", Secret: true,
			Env: []string{"GOOGLE_CHAT_SERVICE_ACCOUNT_JSON", "GOOGLE_APPLICATION_CREDENTIALS"}},
		{Key: Subscription, Title: "Subscription", About: "The Pub/Sub subscription that Google puts what people write into.",
			Help: "Its whole name, as projects/my-project/subscriptions/my-subscription, or its short name with Project set.", Default: "",
			Env: []string{"GOOGLE_CHAT_SUBSCRIPTION_NAME", "GOOGLE_CHAT_SUBSCRIPTION"}},
		{Key: Project, Title: "Project", About: "The Google Cloud project that the subscription is in.",
			Help: "Empty takes the project of the service account.", Default: "", Empty: true,
			Env: []string{"GOOGLE_CHAT_PROJECT_ID", "GOOGLE_CLOUD_PROJECT"}},
	}
	// Google Chat shows no sign of writing of its own, so a message of these words stands for one until the reply takes its place
	settings = append(settings, gatewayconfig.Common(Name, "Google Chat", gatewayconfig.Has{Words: true,
		Display: map[string]any{gatewayconfig.LeafTypingText: ThinkingWords}})...)
	settings = append(settings,
		config.Setting{Key: ClientID, Title: "Sign-in client", About: "The id of an OAuth client that people sign in through to send files.",
			Help: "Google takes files only from a person, so each person allows the agent to send files as them by writing /setup-files " +
				"to it. Make a client of the kind Desktop app in the Google Cloud console.", Default: "",
			Env: []string{"GOOGLE_CHAT_OAUTH_CLIENT_ID"}},
		config.Setting{Key: ClientSecret, Title: "Sign-in secret", About: "The secret of the OAuth client.", Default: "", Secret: true,
			Env: []string{"GOOGLE_CHAT_OAUTH_CLIENT_SECRET"}},
		config.Setting{Key: EventsAudience, Title: "Posted for", About: "Who Google's posts are meant for, when it posts rather than queues.",
			Help: "For a Chat app set to an HTTP endpoint: the address of the endpoint, or the number of the project, whichever the app " +
				"is set to name.", Default: "", Empty: true, Env: []string{"GOOGLE_CHAT_HTTP_EVENTS_AUDIENCE"},
			Advanced: true},
		config.Setting{Key: EventsListen, Title: "Webhook port", About: "The address and port of this computer that takes Google's posts.",
			Help: "Google reaches only public addresses over https, so a tunnel or a proxy forwards to this one. With none, the API " +
				"takes the posts at /api/platforms/googlechat/events.",
			Default: "127.0.0.1:8649", Empty: true, Env: []string{"GOOGLE_CHAT_HTTP_EVENTS_LISTEN"}, Advanced: true},
		config.Setting{Key: EventsPath, Title: "Webhook path", About: "The path of the address that Google posts to.",
			Default: "/googlechat/events", Starts: []string{"/"}, Env: []string{"GOOGLE_CHAT_HTTP_EVENTS_PATH"}, Advanced: true},
		config.Setting{Key: EventsSigner, Title: "Posted by", About: "The service account that Google signs its posts as.",
			Default: DefaultSigner, Env: []string{"GOOGLE_CHAT_HTTP_EVENTS_SERVICE_ACCOUNT_EMAIL"}, Advanced: true},
		config.Setting{Key: APIURL, Title: "Address", About: "The address of the Google Chat API.", Default: DefaultAPIURL,
			Starts: []string{"http://", "https://"}, Env: []string{"GOOGLE_CHAT_API_URL"}, Advanced: true},
		config.Setting{Key: PubSubURL, Title: "Queue address", About: "The address of Pub/Sub, which the subscription is read from.",
			Default: DefaultPubSubURL, Starts: []string{"http://", "https://"}, Env: []string{"GOOGLE_CHAT_PUBSUB_URL"}, Advanced: true},
		config.Setting{Key: KeysURL, Title: "Keys address", About: "The address of the keys that Google signs its posts with.",
			Default: DefaultKeysURL, Starts: []string{"http://", "https://"}, Env: []string{"GOOGLE_CHAT_KEYS_URL"}, Advanced: true},
		config.Setting{Key: AuthURL, Title: "Sign-in address", About: "The address that people sign in with Google at.",
			Default: DefaultAuthURL, Starts: []string{"http://", "https://"}, Env: []string{"GOOGLE_CHAT_AUTH_URL"}, Advanced: true},
		config.Setting{Key: TokenURL, Title: "Token address", About: "The address that a sign-in is turned into a token at.",
			Default: DefaultTokenURL, Starts: []string{"http://", "https://"}, Env: []string{"GOOGLE_CHAT_TOKEN_URL"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Google Chat",
		About:    "A Chat app of yours in Google Workspace",
		Order:    95,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
