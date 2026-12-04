package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "raft"

// Settings each profile has for Raft
const (
	Key = gatewayconfig.Key + "." + Name
	// The profile of the raft program the agent takes part as, and where the program is
	Profile = Key + ".profile"
	Program = Key + ".cli_path"
	// Where hints that something waits arrive: the address, port and path listened on, one port picked when zero, what a hint may
	// weigh at most, and the token whoever sends one shows, made again for each connection when none is set
	Host        = Key + ".host"
	Port        = Key + ".port"
	Path        = Key + ".path"
	MaxBody     = Key + ".max_body_bytes"
	BridgeToken = Key + ".bridge_token"
	// The name of the session hints belong to
	Session = Key + ".runtime_session"
)

const (
	DefaultHost    = "127.0.0.1"
	DefaultPath    = "/wake"
	DefaultSession = "default"
)
