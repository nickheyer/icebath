package config

// Settings keys for the HTTP relay.
const (
	Key = "relay"
	// Enables the relay HTTP server while icebath runs.
	Enabled = Key + ".enabled"
	// Listen address and remote-access toggle.
	Address = Key + ".address"
	Remote  = Key + ".remote"
	// Allowed provider IDs; empty allows all profile providers.
	Providers = Key + ".providers"
)

// DefaultAddress is the default listen address for the relay.
const DefaultAddress = "127.0.0.1:8652"

// Name is the relay service, screen, and slash command name.
const Name = "relay"

// Profile subdirectories and filenames used by the relay.
const (
	Folder      = "relay"
	ClientsName = "clients.json"
	LogName     = "relay.log"
)

// KeyPrefix is the prefix for generated relay client API keys.
const KeyPrefix = "icebath-relay-"

// Notice warns that provider terms govern external use of subscriptions.
const Notice = "Your providers' terms govern whether subscriptions may be used by external applications. You are responsible for all relay traffic."
