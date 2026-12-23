package security

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	relayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/relay/config"
	relayserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/relay/server"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

type checks struct {
	relay *relayserver.Relay
}

// Register registers relay security checks for network exposure, unbounded clients, and file permissions.
func Register(registry *security.Registry, relay *relayserver.Relay) {
	registry.Register(checks{relay: relay})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "relay.reach", Title: "Relay access", Run: c.reach}}
}

func (c checks) reach(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !cfg.GetBool(relayconfig.Enabled) {
		return nil, nil
	}
	var out []security.Finding
	standing := c.relay.Standing(cfg)
	remote := !relayserver.Loopback(cfg.GetString(relayconfig.Address))
	if remote && cfg.GetBool(relayconfig.Remote) {
		out = append(out, security.Finding{Key: "remote", Severity: security.High, Title: "Relay is exposed to other computers",
			About: "The relay listens on " + standing.Address + " without TLS. Anyone on the network who intercepts a client key can use your " +
				"provider accounts.",
			Fix:     "Set Address under Relay to " + relayconfig.DefaultAddress + ", disable Remote access, and use a TLS tunnel for remote access.",
			Repairs: "Set Address under Relay to " + relayconfig.DefaultAddress + " and disable Remote access.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(relayconfig.Address, relayconfig.DefaultAddress); err != nil {
					return "", err
				}
				if err := cfg.Set(relayconfig.Remote, false); err != nil {
					return "", err
				}
				return "Relay restricted to localhost.", nil
			}})
		clients, _ := c.relay.Clients(cfg)
		for _, client := range clients {
			if client.Limit == 0 {
				out = append(out, security.Finding{Key: "unlimited/" + client.Name, Severity: security.Low,
					Title: "Unlimited relay client exposed on network",
					About: "Anyone holding the key for " + client.Name + " can send unlimited requests through your providers.",
					Fix:   "Set a rate limit with /relay limit " + client.Name + " <requests per minute>, or turn off Remote access."})
			}
		}
	}
	path := relayserver.ClientsPath(cfg)
	reach, err := security.Others(path)
	if err != nil {
		return out, err
	}
	if reach.Open() {
		out = append(out, security.Finding{Key: "keys", Severity: security.Medium, Title: "Relay clients file allows " + reach.Said() + " access by others",
			About: reach.Subject() + " can " + reach.Said() + " " + path + ", which controls relay client access.",
			Fix:   "Restrict permissions on " + path + " to your user only.", Repairs: "Restrict " + path + " permissions to owner only.",
			Repair: func(context.Context) (string, error) {
				if err := security.Private(path); err != nil {
					return "", err
				}
				return "Restricted relay clients file permissions to owner only.", nil
			}})
	}
	return out, nil
}
