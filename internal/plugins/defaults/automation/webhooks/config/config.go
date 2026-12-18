package config

// Per-profile webhook settings.
const (
	Key = "webhooks"
	// Maximum events accepted per minute per webhook.
	RateLimit = Key + ".rate_limit"
	// Maximum request payload size in bytes.
	MaxBody = Key + ".max_body"
	// Timeout for webhook filter scripts.
	Script = Key + ".script_timeout"
	// Number of recent delivery records retained.
	Kept = Key + ".kept_deliveries"
	// Maximum events queued on disk while a profile is paused.
	HeldMost = Key + ".held_most"
	// Maximum disk space for events queued while a profile is paused.
	HeldBytes = Key + ".held_bytes"
	// Duration the previous signing secret remains valid after rotation.
	Overlap = Key + ".rotation_overlap"
	// Static webhook routes declared in configuration alongside UI-created hooks.
	Routes = Key + ".routes"
	// Default signing secret for declared routes without an explicit secret.
	Secret = Key + ".secret"
	// Lets the agent create, change, test, and remove the profile's webhooks with its webhook tool.
	Agent = Key + ".allow_agent"
)

// CoalesceWindow and CoalesceMaxWait are the default debounce and max wait durations, in seconds.
const (
	CoalesceWindow  = 30
	CoalesceMaxWait = 300
)

// Global webhook HTTP listener settings shared across all profiles.
const (
	ListenerKey = "webhook_listener"
	// Enable the local webhook HTTP listener.
	Enabled = ListenerKey + ".enabled"
	// Local bind address and port for the HTTP listener.
	Address = ListenerKey + ".address"
	// External base URL (e.g. a tunnel or reverse proxy) used to build webhook URLs.
	Public = ListenerKey + ".public_address"
)

// DefaultAddress is the loopback listener address used when Address is unset.
const DefaultAddress = "127.0.0.1:8644"
