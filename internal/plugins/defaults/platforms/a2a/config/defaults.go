package config

import (
	"os"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access A2A has: whoever reaches the agent was let in by the tokens and the list of agents here, so no agent is asked for a
// code
var Shape = access.Shape{Env: "A2A", Trusted: true}

// DefaultName is the fact an empty Agent name follows, icebath- and this computer's name.
var DefaultName = config.Fact("a2a_agent_name", func() any {
	host, _ := os.Hostname()
	if host == "" {
		return "icebath-agent"
	}
	return "icebath-" + host
})

func Register(cfg *config.Config) {
	settings := gatewayconfig.Common(Name, "A2A", gatewayconfig.Has{Off: true})
	settings = append(settings,
		config.Setting{Key: BearerToken, Title: "Token", About: "The token other agents send to reach your agent.",
			Help: "Without any token your agent answers only programs on this computer.", Default: "", Secret: true,
			Env: []string{"A2A_BEARER_TOKEN"}},
		config.Setting{Key: PeerTokens, Title: "Agent tokens", About: "A token for each agent you know by name, written name:token.",
			Help:   "An agent that sends its own token is known by its name, which the list of trusted agents can hold.",
			Secret: true, Default: []string{}, Split: config.SplitCommas, Entry: &config.Entry{Noun: "token"}, Env: []string{"A2A_PEER_TOKENS"}},
		config.Setting{Key: TrustedPeers, Title: "Trusted agents", About: "The agents whose requests your agent takes.",
			Help:    "Name an agent as its token names it. An agent without a name of its own is known as ip: and its address.",
			Default: []string{}, Split: config.SplitCommas, Entry: &config.Entry{Noun: "agent"}, Env: []string{"A2A_TRUSTED_PEERS"}},
		config.Setting{Key: AnyPeer, Title: "Any agent", About: "Take the requests of every agent that holds a token.", Default: false,
			Env: []string{"A2A_ALLOW_ALL_USERS"}},
		config.Setting{Key: Host, Title: "Host", About: "The address of this computer that icebath listens on.",
			Help: "Any address but this computer's own is used only once a token is set.", Default: DefaultHost, Env: []string{"A2A_HOST"}},
		config.Setting{Key: Port, Title: "Port", About: "The port that icebath listens on.",
			Help: "Profiles that share a host and port each serve their agent under a path of its own.", Default: DefaultPort,
			Counts: "port", Empty: true, Least: config.Num(1), Most: config.Num(65535), Env: []string{"A2A_PORT"}},
		config.Setting{Key: Path, Title: "Path", About: "The part of the address that this profile's agent sits under.",
			Help: "Give each profile its own when several share one host and port.", Default: "", Empty: true, Advanced: true},
		config.Setting{Key: PublicURL, Title: "Public address", About: "The address other agents reach the host and port at.",
			Help:    "Give it when a tunnel or a proxy stands in front of icebath. The path of this profile's agent goes after it.",
			Default: "", Empty: true, Starts: []string{"http://", "https://"}, Env: []string{"A2A_PUBLIC_URL"}},
		config.Setting{Key: AgentName, Title: "Agent name", About: "What your agent is called in the card that other agents read.",
			Default: "", Empty: true, Follows: DefaultName, Env: []string{"A2A_AGENT_NAME"}},
		config.Setting{Key: Description, Title: "Agent description",
			About: "What your agent says it is for, in the card that other agents read.", Default: DefaultDescription,
			Env: []string{"A2A_AGENT_DESCRIPTION"}},
		config.Setting{Key: Toolsets, Title: "Listed tools", About: "The groups of tools your agent card lists as skills.",
			Default: []string{}, Empty: true, Entry: &config.Entry{Noun: "group"}, Advanced: true},
		config.Setting{Key: ProviderOrg, Title: "Provider", About: "Who runs your agent, as other agents are told.", Default: DefaultProviderOrg,
			Env: []string{"A2A_PROVIDER_ORG"}, Advanced: true},
		config.Setting{Key: ProviderURL, Title: "Provider address", About: "The web address of who runs your agent.", Default: "",
			Help: "Empty uses your agent's address.", Empty: true, Starts: []string{"http://", "https://"}, Env: []string{"A2A_PROVIDER_URL"},
			Advanced: true},
		config.Setting{Key: ReplyTimeout, Title: "Reply timeout", About: "How long a request waits for your agent to answer.",
			Default: 5 * time.Minute, Min: config.Bound(time.Second), Advanced: true},
		config.Setting{Key: RateLimit, Title: "Rate limit", About: "How many requests one agent may make in a minute.", Default: 60,
			Counts: "requests", Least: config.Num(1), Env: []string{"A2A_RATE_LIMIT"}, Advanced: true},
		config.Setting{Key: MaxTurns, Title: "Requests per talk",
			About: "How many requests another agent may make in one talk before it is cut off.",
			Help:  "It keeps two agents from answering each other without end.", Default: 5, Counts: "requests",
			Least: config.Num(1), Most: config.Num(20), Env: []string{"A2A_MAX_PINGPONG_TURNS"}, Advanced: true},
		config.Setting{Key: PushSecret, Title: "Notice secret", About: "What signs the notices sent to an address a caller named.",
			Help: "Left as it is, the token signs them.", Default: "", Secret: true, Env: []string{"A2A_PUSH_SECRET"}, Advanced: true},
		config.Setting{Key: Agents, Title: "Other agents", About: "The agents that yours may ask for help, each by a name you give it.",
			Help: "Your agent finds out what one can do, sends it tasks and reads its answers.", Default: map[string]any{},
			Entry: &config.Entry{Noun: "agent", Name: "Agent name", Fields: []config.Setting{
				{Key: AgentURL, Title: "Address", About: "The address that the agent is reached at.", Default: "",
					Starts: []string{"http://", "https://"}, Need: true},
				{Key: AgentToken, Title: "Token", About: "The token sent to the agent with every request.", Default: "", Secret: true},
				{Key: AgentCapabilities, Title: "Good at", About: "What the agent is good at, which a task for several agents is matched by.",
					Default: []string{}, Split: config.SplitCommas, Entry: &config.Entry{Noun: "word"}},
				{Key: AgentTimeout, Title: "Timeout", About: "How long one request to the agent may take.", Default: DefaultAgentTimeout,
					Min: config.Bound(time.Second), Advanced: true},
				{Key: AgentTenant, Title: "Tenant", About: "The name the agent goes by where several share one address.", Default: "",
					Empty: true, Advanced: true},
			}}})
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "A2A",
		About:    "Your agent, served to other agents",
		Order:    230,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
