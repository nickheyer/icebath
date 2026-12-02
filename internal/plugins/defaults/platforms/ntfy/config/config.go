package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "ntfy"

// Settings each profile has for its topic on an ntfy server
const (
	Key = gatewayconfig.Key + "." + Name
	// Address of the server, and the token of an account on it when its topics are protected
	Server = Key + ".server_url"
	Token  = Key + ".token"
	// Topic people publish to, and the topic answers are published on when it is another
	Topic   = Key + ".topic"
	Publish = Key + ".publish_topic"
	// Answers are published as Markdown, which the ntfy apps show formatted
	Markdown = Key + ".markdown"
)

// The public ntfy server
const DefaultServer = "https://ntfy.sh"
