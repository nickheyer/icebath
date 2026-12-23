package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Platform identifier recorded as the session source.
const Name = "ntfy"

// Profile settings for the ntfy topic.
const (
	Key = gatewayconfig.Key + "." + Name
	// ntfy server URL and optional authentication token.
	Server = Key + ".server_url"
	Token  = Key + ".token"
	// Topic for incoming messages and optional separate topic for outgoing replies.
	Topic   = Key + ".topic"
	Publish = Key + ".publish_topic"
	// Send outgoing replies with Markdown formatting enabled.
	Markdown = Key + ".markdown"
)

// Default public ntfy server URL.
const DefaultServer = "https://ntfy.sh"
