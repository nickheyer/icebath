package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "google_chat"

// Settings each profile has for its Chat app in Google Workspace
const (
	Key = gatewayconfig.Key + "." + Name
	// Key of the service account the Chat app acts as: the JSON Google hands out, or the path of the file it is kept in
	ServiceAccount = Key + ".service_account"
	// Pub/Sub subscription Google puts what people write into, and the project a subscription named by its short name is in
	Subscription = Key + ".subscription"
	Project      = Key + ".project_id"
	// For a Chat app Google posts to instead: who the posts are meant for, the address and port of this computer that takes them, the
	// path of the address, and the service account Google signs them as
	EventsAudience = Key + ".events_audience"
	EventsListen   = Key + ".events_listen"
	EventsPath     = Key + ".events_path"
	EventsSigner   = Key + ".events_signer"
	// OAuth client people sign in through to let the agent send files as them, which Google takes from a person alone
	ClientID     = Key + ".oauth_client_id"
	ClientSecret = Key + ".oauth_client_secret"
	// Addresses of Google's: the Chat API, Pub/Sub, where the keys Google signs with are published, and where people sign in
	APIURL    = Key + ".api_url"
	PubSubURL = Key + ".pubsub_url"
	KeysURL   = Key + ".keys_url"
	AuthURL   = Key + ".auth_url"
	TokenURL  = Key + ".token_url"
)

// Variables Project reads, the first set winning: Google Chat's own, which no command gets, then Google Cloud's, which programs of the
// user's own read too, so commands keep getting it
const (
	ProjectEnv      = "GOOGLE_CHAT_PROJECT_ID"
	CloudProjectEnv = "GOOGLE_CLOUD_PROJECT"
)

// What the message that stands for the sign of writing says unless the profile set other words
const ThinkingWords = "icebath is thinking..."

// Google's own addresses, which the profile's may stand in for, and the service account Google signs its posts as
const (
	DefaultAPIURL    = "https://chat.googleapis.com"
	DefaultPubSubURL = "https://pubsub.googleapis.com"
	DefaultKeysURL   = "https://www.googleapis.com"
	DefaultAuthURL   = "https://accounts.google.com/o/oauth2/auth"
	DefaultTokenURL  = "https://oauth2.googleapis.com/token"
	DefaultSigner    = "chat@system.gserviceaccount.com"
)
