package security

import (
	"context"
	"net"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	a2aconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/a2a/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

type checks struct{}

// Register registers A2A security checks for weak tokens, open access, and unencrypted listeners.
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "a2a.reach", Title: "A2A exposure", Run: reach}}
}

// tokenLength is the minimum recommended length for an A2A bearer token.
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
	out = append(out, security.Finding{Key: "plain", Severity: security.Medium, Title: "A2A is exposed over plain HTTP",
		About: "The agent listens at " + address + ", exposing peer tokens and requests in plaintext on the network.",
		Fix:   "Set A2A Host to 127.0.0.1 and place an HTTPS reverse proxy or tunnel in front of it, setting Public address to that URL."})
	if cfg.GetBool(a2aconfig.AnyPeer) && token != "" {
		out = append(out, security.Finding{Key: "any", Severity: security.High, Title: "Any agent with the shared token can access yours",
			About:   "Any agent is enabled, so anyone with the shared A2A token can invoke your agent and its tools.",
			Fix:     "Disable Any agent and list allowed peers in Trusted agents with individual tokens.",
			Repairs: "Disables Any agent so only peers listed in Trusted agents are allowed.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(a2aconfig.AnyPeer, false); err != nil {
					return "", err
				}
				return "Restricted A2A access to trusted agents only.", nil
			}})
	}
	if token != "" && len(token) < tokenLength {
		out = append(out, security.Finding{Key: "token", Severity: security.Medium, Title: "A2A token is too short",
			About: "The token is shorter than 16 characters and can be guessed quickly over the network.",
			Fix:   "Set the A2A Token to at least 32 random characters and update the token on peer agents."})
	}
	return out, nil
}
