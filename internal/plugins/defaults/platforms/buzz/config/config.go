package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Name is the platform identifier recorded in session metadata.
const Name = "buzz"

// Buzz platform configuration keys.
const (
	Key = gatewayconfig.Key + "." + Name
	// Community relay URL, account private key, and fallback credentials file.
	RelayURL    = Key + ".relay_url"
	PrivateKey  = Key + ".private_key"
	Credentials = Key + ".credentials_file"
	// Owner approval auth tag for communities that require it.
	AuthTag = Key + ".auth_tag"
	// Buzz CLI path, channel filter, receive transport mode, and poll interval.
	Program      = Key + ".cli_path"
	Channels     = Key + ".channels"
	Transport    = Key + ".transport"
	PollInterval = Key + ".poll_interval"
	// Allowed attachment download hosts and users who receive reaction-only acknowledgments.
	AttachmentHosts = Key + ".attachment_hosts"
	ReactionOnly    = Key + ".reaction_only_users"
)

// Receive transport modes.
const (
	TransportAuto   = "auto"
	TransportSocket = "websocket"
	TransportPoll   = "poll"
)
