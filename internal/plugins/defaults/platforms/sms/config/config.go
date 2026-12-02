package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "sms"

// Settings each profile has for its phone number on Twilio
const (
	Key = gatewayconfig.Key + "." + Name
	// Account the number is of, and the token that signs its requests
	AccountSID = Key + ".account_sid"
	AuthToken  = Key + ".auth_token"
	// The number messages are sent from, with its plus sign and country code
	PhoneNumber = Key + ".phone_number"
	// Address and port of this computer Twilio's posts are taken on, the path of the address, and the public address Twilio posts to,
	// which its signatures are made over
	WebhookListen = Key + ".webhook_listen"
	WebhookPath   = Key + ".webhook_path"
	WebhookURL    = Key + ".webhook_url"
	// Address of Twilio's API
	BaseURL = Key + ".base_url"
)

// Address of Twilio's own API, which the profile's may stand in for
const DefaultBaseURL = "https://api.twilio.com"
