package doctor

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	relayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/relay/config"
	relayserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/relay/server"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	relay *relayserver.Relay
}

func Register(registry *doctor.Registry, relay *relayserver.Relay) {
	registry.Register(checks{relay: relay})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "relay.listen", Title: "Relay", Area: doctor.AreaNetwork, Order: 60, Run: c.listen},
		{Name: "relay.clients", Title: "Relay clients", Area: doctor.AreaNetwork, Order: 61, Run: c.clients},
	}
}

// listen checks whether an enabled relay is actively listening on an appropriate address.
func (c checks) listen(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	standing := c.relay.Standing(cfg)
	if !standing.On {
		return nil, nil
	}
	findings := []doctor.Finding{{Status: doctor.Note, Text: "External applications can access your providers through the relay", Key: "terms",
		Detail: relayconfig.Notice}}
	if !standing.Listening {
		return append(findings, doctor.Finding{Status: doctor.Fail, Text: "Relay is enabled but not listening", Key: "down",
			Detail: strs.Full(standing.Problem), Fix: "Choose another address with /settings relay.address, or turn the relay off with /relay off."}), nil
	}
	finding := doctor.Finding{Status: doctor.Good, Text: "Relay is listening", Detail: standing.URL}
	if !relayserver.Loopback(standing.Address) {
		finding = doctor.Finding{Status: doctor.Warn, Text: "Relay is exposed on the network without TLS", Key: "remote",
			Detail: standing.Address, Fix: "Set /settings relay.address to " + relayconfig.DefaultAddress + " and reach it from other computers over a " +
				"TLS tunnel."}
	}
	return append(findings, finding), nil
}

// clients checks that the relay client store is readable and has at least one client.
func (c checks) clients(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(relayconfig.Enabled) {
		return nil, nil
	}
	clients, err := c.relay.Clients(cfg)
	switch {
	case err != nil:
		return []doctor.Finding{{Status: doctor.Fail, Text: "Relay clients file could not be read", Key: "unread", Detail: strs.Full(err.Error()),
			Fix: "Remove the corrupted file and add the clients again with /relay add <name>."}}, nil
	case len(clients) == 0:
		return []doctor.Finding{{Status: doctor.Warn, Text: "Relay has no configured clients", Key: "none",
			Fix: "Create a client key with /relay add <name>, or turn the relay off with /relay off."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Relay has " + strs.Count(len(clients), "client")}}, nil
}
