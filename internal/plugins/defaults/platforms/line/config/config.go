package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "line"

// Settings each profile has for its official account on LINE
const (
	Key = gatewayconfig.Key + "." + Name
	// Token the account sends with, and the secret LINE signs its posts with
	AccessToken = Key + ".channel_access_token"
	Secret      = Key + ".channel_secret"
	// Address and port of this computer LINE's posts are taken on, the path of the address, and the public address LINE reaches this
	// computer at, which the files of a reply are served under
	WebhookListen = Key + ".webhook_listen"
	WebhookPath   = Key + ".webhook_path"
	PublicURL     = Key + ".public_url"
	// Addresses of LINE's API and of the one its files are read from
	BaseURL = Key + ".base_url"
	DataURL = Key + ".data_url"
	// How long a reply may take before the free answer to its message is spent on a button that fetches the reply once it is written,
	// never when zero
	SlowReply = Key + ".slow_response_threshold"
	// What is sent with that button, its label, and what a press of it is answered with once the reply was given, once the reply stopped
	// with no answer and once the reply is no longer kept
	PendingText     = Key + ".pending_text"
	ButtonLabel     = Key + ".button_label"
	DeliveredText   = Key + ".delivered_text"
	InterruptedText = Key + ".interrupted_text"
	ExpiredText     = Key + ".expired_text"
)

// Addresses of LINE's own API and of the one its files are read from, which the profile's may stand in for
const (
	DefaultBaseURL = "https://api.line.me"
	DefaultDataURL = "https://api-data.line.me"
)
