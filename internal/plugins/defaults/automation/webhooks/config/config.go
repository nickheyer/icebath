package config

// Settings each profile has for its own webhooks
const (
	Key = "webhooks"
	// Events one webhook takes a minute
	RateLimit = Key + ".rate_limit"
	// Largest event taken
	MaxBody = Key + ".max_body"
	// Longest a webhook's script may run
	Script = Key + ".script_timeout"
	// Events received that the list of deliveries keeps
	Kept = Key + ".kept_deliveries"
	// How long a webhook takes the secret it had before a rotation beside its new one
	Overlap = Key + ".rotation_overlap"
	// Webhooks the settings declare by name, beside those made on the screen, each a table of its fields
	Routes = Key + ".routes"
	// Secret of every declared route that sets none of its own
	Secret = Key + ".secret"
)

// CoalesceWindow and CoalesceMaxWait are a group's default quiet and longest wait, in seconds.
const (
	CoalesceWindow  = 30
	CoalesceMaxWait = 300
)

// Settings of the one listener of this computer that services post the events of every profile to, kept once for every profile
const (
	ListenerKey = "webhook_listener"
	// The listener takes events services post to icebath
	Enabled = ListenerKey + ".enabled"
	// Address and port of this computer it listens on
	Address = ListenerKey + ".address"
	// Address services reach the listener at, such as a tunnel's, when it is not this computer's
	Public = ListenerKey + ".public_address"
)

// Address the listener takes when none is set, which this computer alone reaches
const DefaultAddress = "127.0.0.1:8644"
