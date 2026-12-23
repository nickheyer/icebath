package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Name is the platform identifier recorded on SMS sessions.
const Name = "sms"

// Configuration keys for a profile's Twilio SMS number.
const (
	Key = gatewayconfig.Key + "." + Name
	// Twilio account credentials.
	AccountSID = Key + ".account_sid"
	AuthToken  = Key + ".auth_token"
	// Outgoing phone number in E.164 format (+ and country code).
	PhoneNumber = Key + ".phone_number"
	// Local webhook listener address, path, and public URL used for signature verification.
	WebhookListen = Key + ".webhook_listen"
	WebhookPath   = Key + ".webhook_path"
	WebhookURL    = Key + ".webhook_url"
	// Base URL for the Twilio API.
	BaseURL = Key + ".base_url"
)

// DefaultBaseURL is the production Twilio API base URL.
const DefaultBaseURL = "https://api.twilio.com"
