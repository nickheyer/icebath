package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Platform identifier recorded as the session source.
const Name = "google_chat"

// Profile settings for the Google Workspace Chat app.
const (
	Key = gatewayconfig.Key + "." + Name
	// Service account key JSON or path to the key file.
	ServiceAccount = Key + ".service_account"
	// Pub/Sub subscription for incoming messages and the GCP project used to qualify short subscription names.
	Subscription = Key + ".subscription"
	Project      = Key + ".project_id"
	// HTTP push webhook settings: expected token audience, local listen address, URL path, and expected signer email.
	EventsAudience = Key + ".events_audience"
	EventsListen   = Key + ".events_listen"
	EventsPath     = Key + ".events_path"
	EventsSigner   = Key + ".events_signer"
	// Spaces whose members are listed to learn the app's own user ID, the most subscription messages read in one pull, and whether each
	// incoming event is logged with secrets removed.
	BootstrapSpaces = Key + ".bootstrap_spaces"
	MaxMessages     = Key + ".max_messages"
	DebugRaw        = Key + ".debug_raw"
	// OAuth client credentials used when users authorize the agent to upload files on their behalf.
	ClientID     = Key + ".oauth_client_id"
	ClientSecret = Key + ".oauth_client_secret"
	// Google API base URLs (overridable for testing or proxies).
	APIURL    = Key + ".api_url"
	PubSubURL = Key + ".pubsub_url"
	KeysURL   = Key + ".keys_url"
	AuthURL   = Key + ".auth_url"
	TokenURL  = Key + ".token_url"
)

// Environment variables checked by Project in priority order (GOOGLE_CLOUD_PROJECT remains visible to subprocesses).
const (
	ProjectEnv      = "GOOGLE_CHAT_PROJECT_ID"
	CloudProjectEnv = "GOOGLE_CLOUD_PROJECT"
)

// Default placeholder text posted while generating a reply.
const ThinkingWords = "icebath is thinking..."

// Default Google endpoints and service account signer.
const (
	DefaultAPIURL    = "https://chat.googleapis.com"
	DefaultPubSubURL = "https://pubsub.googleapis.com"
	DefaultKeysURL   = "https://www.googleapis.com"
	DefaultAuthURL   = "https://accounts.google.com/o/oauth2/auth"
	DefaultTokenURL  = "https://oauth2.googleapis.com/token"
	DefaultSigner    = "chat@system.gserviceaccount.com"
)
