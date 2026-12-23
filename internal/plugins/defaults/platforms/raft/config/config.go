package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Name is the Raft platform identifier.
const Name = "raft"

// Raft configuration keys.
const (
	Key = gatewayconfig.Key + "." + Name
	// Raft CLI profile slug and binary path.
	Profile = Key + ".profile"
	Program = Key + ".cli_path"
	// Wake listener address, port (0 picks a free port), path, body limit, and auth token.
	Host        = Key + ".host"
	Port        = Key + ".port"
	Path        = Key + ".path"
	MaxBody     = Key + ".max_body_bytes"
	BridgeToken = Key + ".bridge_token"
	// Runtime session ID for incoming Raft wake hints.
	Session = Key + ".runtime_session"
)

const (
	DefaultHost    = "127.0.0.1"
	DefaultPath    = "/wake"
	DefaultSession = "default"
)
