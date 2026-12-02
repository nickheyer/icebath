package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "irc"

// Settings each profile has for its nick on an IRC network
const (
	Key = gatewayconfig.Key + "." + Name
	// Server of the network and the port it listens on, and whether the connection is encrypted
	Server = Key + ".server"
	Port   = Key + ".port"
	TLS    = Key + ".use_tls"
	// Nick the profile goes by, the password of the server and the password NickServ knows the nick by
	Nickname         = Key + ".nickname"
	ServerPassword   = Key + ".server_password"
	NickServPassword = Key + ".nickserv_password"
	// Channels joined once connected
	Channels = Key + ".channels"
	// Most bytes of text one line of an answer carries before the rest goes on the next
	LineLength = Key + ".max_message_length"
)
