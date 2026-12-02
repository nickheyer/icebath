package config

import (
	"time"

	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// Name of the app, which its sessions record as their source
const Name = "a2a"

// Settings each profile has for serving its agent to other agents
const (
	Key = gatewayconfig.Key + "." + Name
	// Where the agent is served: the host and port icebath listens on, the part of the path the profile's agent sits under when several
	// profiles share them, and the address other agents reach the host and port at
	Host      = Key + ".host"
	Port      = Key + ".port"
	Path      = Key + ".path"
	PublicURL = Key + ".public_url"
	// What the agent says of itself to those who ask: its name, what it is for, which groups of its tools it lists, and who runs it
	AgentName   = Key + ".agent_name"
	Description = Key + ".agent_description"
	Toolsets    = Key + ".advertised_toolsets"
	ProviderOrg = Key + ".provider_org"
	ProviderURL = Key + ".provider_url"
	// Who may ask: the token any agent may hold, the tokens of agents known by name, the agents whose requests are taken, and whether
	// every agent that holds a token is taken
	BearerToken  = Key + ".bearer_token"
	PeerTokens   = Key + ".peer_tokens"
	TrustedPeers = Key + ".trusted_peers"
	AnyPeer      = Key + ".allow_all_users"
	// How long a request waits for the agent's answer, how many requests one agent may make in a minute, and how many requests another
	// agent may make in one talk before the talk is cut off
	ReplyTimeout = Key + ".reply_timeout"
	RateLimit    = Key + ".rate_limit"
	MaxTurns     = Key + ".max_pingpong_turns"
	// What the notices sent to an address a caller named are signed with
	PushSecret = Key + ".push_secret"
	// The other agents the profile's agent may ask, by the name it knows each by
	Agents = Key + ".agents"
)

// Fields of one of the other agents: where it is reached, the token it is sent, what it is good at, how long one request to it may
// take, and the name it goes by where several agents share its address
const (
	AgentURL          = "url"
	AgentToken        = "token"
	AgentCapabilities = "capabilities"
	AgentTimeout      = "timeout"
	AgentTenant       = "tenant"
)

// How long a request to another agent may take unless its entry says
const DefaultAgentTimeout = 2 * time.Minute

// What the settings hold until a person sets them
const (
	DefaultHost        = "127.0.0.1"
	DefaultPort        = 9900
	DefaultDescription = "A general-purpose icebath agent that other agents reach over A2A."
	DefaultProviderOrg = "icebath"
)
