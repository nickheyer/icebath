package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Name is the Signal platform identifier.
const Name = "signal"

// Signal configuration keys.
const (
	Key = gatewayconfig.Key + "." + Name
	// Base URL for the signal-cli HTTP daemon.
	HTTPURL = Key + ".http_url"
	// Registered Signal account phone number.
	Account = Key + ".account"
	// Whether to ignore incoming Signal stories.
	IgnoreStories = Key + ".ignore_stories"
)

// DefaultURL is the default signal-cli HTTP daemon address.
const DefaultURL = "http://127.0.0.1:8080"
