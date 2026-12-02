package security

import (
	"context"
	"net"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	a2aconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/a2a/config"
	"github.com/nickheyer/icebath/v2/internal/security"
)

type checks struct{}

// Who can reach the agent a profile serves to other agents: every agent that holds the one shared token, a token short enough to guess,
// and a port other computers reach unencrypted
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "a2a.reach", Title: "Agents that reach yours", Run: reach}}
}

// Fewest characters of a token no one guesses
const tokenLength = 16

func reach(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	host := strings.TrimSpace(cfg.GetString(a2aconfig.Host))
	token := cfg.GetString(a2aconfig.BearerToken)
	if !cfg.GetBool(gatewayconfig.Enabled(a2aconfig.Name)) || !security.Listening(net.JoinHostPort(host, "0")) ||
		token == "" && len(cfg.GetStringSlice(a2aconfig.PeerTokens)) == 0 {
		return nil, nil
	}
	var out []security.Finding
	address := net.JoinHostPort(host, strconv.Itoa(cfg.GetInt(a2aconfig.Port)))
	out = append(out, security.Finding{Key: "plain", Severity: security.Medium, Title: "Other agents reach yours over plain HTTP",
		About: "The agent listens at " + address + ", so the tokens other agents send and what they ask cross the network unencrypted, where " +
			"others on it read them and reuse the tokens.",
		Fix: "Set Host to 127.0.0.1 in the settings of A2A and put a tunnel or a proxy that adds HTTPS in front of it, giving its address " +
			"as Public address."})
	if cfg.GetBool(a2aconfig.AnyPeer) && token != "" {
		out = append(out, security.Finding{Key: "any", Severity: security.High, Title: "Every agent that holds the shared token drives yours",
			About: "Any agent is on, so whoever holds the one token of A2A, every agent it was ever given to among them, has your agent do " +
				"what it asks, its tools with it.",
			Fix:     "Turn Any agent off and name the agents you take requests from in Trusted agents, each with a token of its own.",
			Repairs: "Turns Any agent off, so only the agents Trusted agents names are taken.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(a2aconfig.AnyPeer, false); err != nil {
					return "", err
				}
				return "Only the trusted agents reach yours now.", nil
			}})
	}
	if token != "" && len(token) < tokenLength {
		out = append(out, security.Finding{Key: "token", Severity: security.Medium, Title: "The token of A2A is short enough to guess",
			About: "It is shorter than 16 characters, so an agent that reaches the port guesses it in little time.",
			Fix:   "Give Token of A2A 32 random characters or more, and hand the new one to the agents that need it."})
	}
	return out, nil
}
