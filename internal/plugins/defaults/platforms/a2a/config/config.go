package config

import (
	"time"

	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// Name is the platform identifier recorded in session metadata.
const Name = "a2a"

// A2A server and client configuration keys.
const (
	Key = gatewayconfig.Key + "." + Name
	// Listener address, profile subpath, and external URL.
	Host      = Key + ".host"
	Port      = Key + ".port"
	Path      = Key + ".path"
	PublicURL = Key + ".public_url"
	// Agent card metadata: display name, description, advertised toolsets, and provider info.
	AgentName   = Key + ".agent_name"
	Description = Key + ".agent_description"
	Toolsets    = Key + ".advertised_toolsets"
	ProviderOrg = Key + ".provider_org"
	ProviderURL = Key + ".provider_url"
	// Peer authentication and authorization settings.
	BearerToken  = Key + ".bearer_token"
	PeerTokens   = Key + ".peer_tokens"
	TrustedPeers = Key + ".trusted_peers"
	AnyPeer      = Key + ".allow_all_users"
	// Reply timeout, per-peer rate limit, and maximum exchange turns per context.
	ReplyTimeout = Key + ".reply_timeout"
	RateLimit    = Key + ".rate_limit"
	MaxTurns     = Key + ".max_pingpong_turns"
	// HMAC secret for signing push notifications.
	PushSecret = Key + ".push_secret"
	// Trust anchors (an inline JWKS or a path to one) for other agents' card signatures, and whether a verified signature is required.
	TrustedSigners   = Key + ".trusted_signers"
	RequireSignature = Key + ".require_card_signature"
	// Configured outbound peer agents keyed by name.
	Agents = Key + ".agents"
)

// Peer entry field keys.
const (
	AgentURL          = "url"
	AgentToken        = "token"
	AgentCapabilities = "capabilities"
	AgentTimeout      = "timeout"
	AgentTenant       = "tenant"
)

// DefaultAgentTimeout is the default timeout for outbound peer requests.
const DefaultAgentTimeout = 2 * time.Minute

// Default A2A listener and agent card values.
const (
	DefaultHost        = "127.0.0.1"
	DefaultPort        = 9900
	DefaultDescription = "General-purpose icebath agent."
	DefaultProviderOrg = "icebath"
)
