package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Platform identifier recorded as the session source.
const Name = "irc"

// Profile settings for the IRC client.
const (
	Key = gatewayconfig.Key + "." + Name
	// IRC server hostname, port, and TLS toggle.
	Server = Key + ".server"
	Port   = Key + ".port"
	TLS    = Key + ".use_tls"
	// Bot nickname, server password, and NickServ password.
	Nickname         = Key + ".nickname"
	ServerPassword   = Key + ".server_password"
	NickServPassword = Key + ".nickserv_password"
	// Channels to join automatically on connect.
	Channels = Key + ".channels"
	// Maximum message bytes per IRC line before wrapping.
	LineLength = Key + ".max_message_length"
)
