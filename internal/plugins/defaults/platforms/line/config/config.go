package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Platform identifier recorded as the session source.
const Name = "line"

// Profile settings for the LINE Official Account.
const (
	Key = gatewayconfig.Key + "." + Name
	// Channel access token and webhook signing secret.
	AccessToken = Key + ".channel_access_token"
	Secret      = Key + ".channel_secret"
	// Local webhook listener address, URL path, and public HTTPS base URL for webhooks and attachment downloads.
	WebhookListen = Key + ".webhook_listen"
	WebhookPath   = Key + ".webhook_path"
	PublicURL     = Key + ".public_url"
	// LINE Messaging API and content data base URLs.
	BaseURL = Key + ".base_url"
	DataURL = Key + ".data_url"
	// Delay before spending the free reply token on a retrieval button (0 disables).
	SlowReply = Key + ".slow_response_threshold"
	// Text prompts and labels for delayed-reply retrieval buttons.
	PendingText     = Key + ".pending_text"
	ButtonLabel     = Key + ".button_label"
	DeliveredText   = Key + ".delivered_text"
	InterruptedText = Key + ".interrupted_text"
	ExpiredText     = Key + ".expired_text"
)

// Default LINE API base URLs.
const (
	DefaultBaseURL = "https://api.line.me"
	DefaultDataURL = "https://api-data.line.me"
)
