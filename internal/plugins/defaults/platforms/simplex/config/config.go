package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Name is the SimpleX platform identifier.
const Name = "simplex"

// SimpleX Chat configuration keys.
const (
	Key = gatewayconfig.Key + "." + Name
	// WebSocket URL for the local simplex-chat daemon.
	SocketURL = Key + ".ws_url"
	// Automatically accept incoming contact requests.
	AutoAccept = Key + ".auto_accept"
)

// UsualSocketURL is the standard local simplex-chat WebSocket address.
const UsualSocketURL = "ws://127.0.0.1:5225"
