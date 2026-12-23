package config

import (
	"os"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// Shape defines A2A access rules: peers are authenticated by tokens and trusted-peer lists, so no pairing code is requested.
var Shape = access.Shape{Env: "A2A", Trusted: true}

// agentName returns the default agent name, "icebath-<hostname>", or "icebath-agent" when the host has no name.
func agentName() any {
	host, _ := os.Hostname()
	if host == "" {
		return "icebath-agent"
	}
	return "icebath-" + host
}

func Register(cfg *config.Config) {
	// An empty agent name follows the host fact holding the default name.
	named := config.Fact("a2a_agent_name", agentName)
	settings := gatewayconfig.Common(Name, "A2A", gatewayconfig.Has{Off: true})
	settings = append(settings,
		config.Setting{Key: BearerToken, Title: "Token", About: "Token required for incoming agent requests.",
			Help: "Without a token, only local programs can connect.", Default: "", Secret: true,
			Env: []string{"A2A_BEARER_TOKEN"}},
		config.Setting{Key: PeerTokens, Title: "Agent tokens", About: "Named agent tokens in name:token format.",
			Help:   "Use these names in Trusted agents to control access.",
			Secret: true, Default: []string{}, Split: config.SplitCommas, Entry: &config.Entry{Noun: "token"}, Env: []string{"A2A_PEER_TOKENS"}},
		config.Setting{Key: TrustedPeers, Title: "Trusted agents", About: "Agents allowed to make requests.",
			Help:    "Use the name assigned to its token, or ip:address for an unnamed agent.",
			Default: []string{}, Split: config.SplitCommas, Entry: &config.Entry{Noun: "agent"}, Env: []string{"A2A_TRUSTED_PEERS"}},
		config.Setting{Key: AnyPeer, Title: "Any agent", About: "Accept requests from any agent with a valid token.", Default: false,
			Env: []string{"A2A_ALLOW_ALL_USERS"}},
		config.Setting{Key: Host, Title: "Host", About: "Local address to listen on.",
			Help: "A token is required to listen beyond localhost.", Default: DefaultHost, Env: []string{"A2A_HOST"}},
		config.Setting{Key: Port, Title: "Port", About: "Port to listen on.",
			Help: "Profiles sharing a host and port must use separate paths.", Default: DefaultPort,
			Counts: "port", Empty: true, Least: config.Num(1), Most: config.Num(65535), Env: []string{"A2A_PORT"}},
		config.Setting{Key: Path, Title: "Path", About: "URL path for this profile's agent.",
			Help: "Use a unique path for each profile sharing a host and port.", Default: "", Empty: true, Advanced: true},
		config.Setting{Key: PublicURL, Title: "Public address", About: "Public URL for incoming agent requests.",
			Help:    "Set when using a tunnel or proxy. This profile's agent path is appended.",
			Default: "", Empty: true, Starts: []string{"http://", "https://"}, Env: []string{"A2A_PUBLIC_URL"}},
		config.Setting{Key: AgentName, Title: "Agent name", About: "Name shown in your agent card.",
			Default: "", Empty: true, Follows: named, Env: []string{"A2A_AGENT_NAME"}},
		config.Setting{Key: Description, Title: "Agent description",
			About: "Description of your agent's purpose on the agent card.", Default: DefaultDescription,
			Env: []string{"A2A_AGENT_DESCRIPTION"}},
		config.Setting{Key: Toolsets, Title: "Listed tools", About: "Tool groups to list as skills in your agent card.",
			Default: []string{}, Empty: true, Entry: &config.Entry{Noun: "group"}, Split: config.SplitCommas,
			Env: []string{"A2A_ADVERTISED_TOOLSETS"}, Advanced: true},
		config.Setting{Key: ProviderOrg, Title: "Provider", About: "Organization listed as the agent provider.", Default: DefaultProviderOrg,
			Env: []string{"A2A_PROVIDER_ORG"}, Advanced: true},
		config.Setting{Key: ProviderURL, Title: "Provider address", About: "Provider's website URL.", Default: "",
			Help: "Leave empty to use your agent's URL.", Empty: true, Starts: []string{"http://", "https://"}, Env: []string{"A2A_PROVIDER_URL"},
			Advanced: true},
		config.Setting{Key: ReplyTimeout, Title: "Reply timeout", About: "Maximum time to wait for a reply.",
			Default: 5 * time.Minute, Min: config.Bound(time.Second), Env: []string{"A2A_REPLY_TIMEOUT"}, Advanced: true},
		config.Setting{Key: RateLimit, Title: "Rate limit", About: "Maximum requests per agent per minute.", Default: 60,
			Counts: "requests", Least: config.Num(1), Env: []string{"A2A_RATE_LIMIT"}, Advanced: true},
		config.Setting{Key: MaxTurns, Title: "Exchange limit",
			About: "Maximum requests from another agent in one exchange.",
			Help:  "Prevents endless exchanges between agents.", Default: 5, Counts: "requests",
			Least: config.Num(1), Most: config.Num(20), Env: []string{"A2A_MAX_PINGPONG_TURNS"}, Advanced: true},
		config.Setting{Key: PushSecret, Title: "Notification secret", About: "Secret for signing outgoing push notifications.",
			Help: "Leave empty to use the bearer token.", Default: "", Secret: true, Env: []string{"A2A_PUSH_SECRET"}, Advanced: true},
		config.Setting{Key: TrustedSigners, Title: "Trusted card signers", About: "Public keys trusted to sign other agents' cards.",
			Help:    "A JWKS JSON object, or the path to a file holding one. A signed card that no listed key verifies is refused.",
			Default: "", Empty: true, Env: []string{"A2A_TRUSTED_SIGNERS"}, Advanced: true},
		config.Setting{Key: RequireSignature, Title: "Require signed cards",
			About: "Refuse other agents whose card no trusted key signed.",
			Help:  "Also refuses an agent whose card cannot be fetched, since nothing can be verified.", Default: false,
			Env: []string{"A2A_REQUIRE_CARD_SIGNATURE"}, Advanced: true},
		config.Setting{Key: Agents, Title: "Other agents", About: "Agents available for delegation, keyed by name.",
			Help: "Your agent can discover their capabilities, delegate tasks, and read their responses.", Default: map[string]any{},
			Entry: &config.Entry{Noun: "agent", Name: "Agent name", Fields: []config.Setting{
				{Key: AgentURL, Title: "Address", About: "Agent URL.", Default: "",
					Starts: []string{"http://", "https://"}, Need: true},
				{Key: AgentToken, Title: "Token", About: "Token to send with each request.", Default: "", Secret: true},
				{Key: AgentCapabilities, Title: "Capabilities", About: "Capabilities used to match the agent to tasks.",
					Default: []string{}, Split: config.SplitCommas, Entry: &config.Entry{Noun: "word"}},
				{Key: AgentTimeout, Title: "Timeout", About: "Maximum time for a request to this agent.", Default: DefaultAgentTimeout,
					Min: config.Bound(time.Second), Advanced: true},
				{Key: AgentTenant, Title: "Tenant", About: "Tenant name when multiple agents share a URL.", Default: "",
					Empty: true, Advanced: true},
			}}})
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "A2A",
		About:    "Connect with other agents",
		Order:    230,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape))),
	}})
}
