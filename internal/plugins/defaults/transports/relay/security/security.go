package security

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	relayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/config"
	relayserver "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/server"
	"github.com/nickheyer/icebath/v2/internal/security"
)

type checks struct {
	relay *relayserver.Relay
}

// What lets the relay lend the profile's sign-ins further than the person meant: an address other computers reach, its clients' file
// open to others, and a client of no limit on such an address
func Register(registry *security.Registry, relay *relayserver.Relay) {
	registry.Register(checks{relay: relay})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "relay.reach", Title: "Who the relay serves", Run: c.reach}}
}

func (c checks) reach(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !cfg.GetBool(relayconfig.Enabled) {
		return nil, nil
	}
	var out []security.Finding
	standing := c.relay.Standing(cfg)
	remote := !relayserver.Loopback(cfg.GetString(relayconfig.Address))
	if remote && cfg.GetBool(relayconfig.Remote) {
		out = append(out, security.Finding{Key: "remote", Severity: security.High, Title: "Other computers reach the relay of your sign-ins",
			About: "The relay takes requests at " + standing.Address + ", which other computers reach, and its keys cross the network " +
				"without TLS, so anyone who sees one uses your providers' subscriptions as you.",
			Fix: "Set Address under Relay to " + relayconfig.DefaultAddress + " and turn Other computers off, and reach it from elsewhere " +
				"through a tunnel of TLS.",
			Repairs: "Sets Address under Relay to " + relayconfig.DefaultAddress + " and turns Other computers off.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(relayconfig.Address, relayconfig.DefaultAddress); err != nil {
					return "", err
				}
				if err := cfg.Set(relayconfig.Remote, false); err != nil {
					return "", err
				}
				return "The relay takes requests from this computer alone now.", nil
			}})
		clients, _ := c.relay.Clients(cfg)
		for _, client := range clients {
			if client.Limit == 0 {
				out = append(out, security.Finding{Key: "unlimited/" + client.Name, Severity: security.Low,
					Title: "A client of the relay has no limit, on an address other computers reach",
					About: "Whoever holds the key of " + client.Name + " may send as many requests as your providers take, using up your " +
						"subscriptions' limits.",
					Fix: "Give " + client.Name + " a number of requests a minute on the page of the relay, or keep the relay to this computer."})
			}
		}
	}
	path := relayserver.ClientsPath(cfg)
	reach, err := security.Others(path)
	if err != nil {
		return out, err
	}
	if reach.Open() {
		out = append(out, security.Finding{Key: "keys", Severity: security.Medium, Title: "Others can " + reach.Said() + " the clients of the relay",
			About: reach.Subject() + " may " + reach.Said() + " " + path + ", which says who may use your sign-ins through the relay.",
			Fix:   "Let only you read and change " + path + ".", Repairs: "Makes " + path + " yours alone.",
			Repair: func(context.Context) (string, error) {
				if err := security.Private(path); err != nil {
					return "", err
				}
				return "Only you read and change the clients of the relay now.", nil
			}})
	}
	return out, nil
}
