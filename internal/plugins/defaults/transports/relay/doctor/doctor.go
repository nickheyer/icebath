package doctor

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	relayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/config"
	relayserver "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/server"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
		{Name: "relay.clients", Title: "Clients of the relay", Area: doctor.AreaNetwork, Order: 61, Run: c.clients},
	}
}

// Whether the relay the profile turned on takes requests, and what the terms of the providers mean for it
func (c checks) listen(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	standing := c.relay.Standing(cfg)
	if !standing.On {
		return nil, nil
	}
	findings := []doctor.Finding{{Status: doctor.Note, Text: "Other programs use your providers through the relay", Key: "terms",
		Detail: relayconfig.Notice}}
	if !standing.Listening {
		return append(findings, doctor.Finding{Status: doctor.Fail, Text: "The relay is on but takes no requests", Key: "down",
			Detail: strs.Full(standing.Problem), Fix: "Pick another Address under Relay in the settings, or turn Take requests off."}), nil
	}
	finding := doctor.Finding{Status: doctor.Good, Text: "The relay takes requests", Detail: "http://" + standing.Address + "/v1"}
	if !relayserver.Loopback(standing.Address) {
		finding = doctor.Finding{Status: doctor.Warn, Text: "Other computers reach the relay, its keys sent without TLS", Key: "remote",
			Detail: standing.Address, Fix: "Set Address under Relay to " + relayconfig.DefaultAddress + ", and reach it from elsewhere through a " +
				"tunnel of TLS."}
	}
	return append(findings, finding), nil
}

// Whether the relay has clients it can read, as it serves nobody else
func (c checks) clients(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(relayconfig.Enabled) {
		return nil, nil
	}
	clients, err := c.relay.Clients(cfg)
	switch {
	case err != nil:
		return []doctor.Finding{{Status: doctor.Fail, Text: "The clients of the relay can't be read", Key: "unread", Detail: strs.Full(err.Error()),
			Fix: "Remove the file it names, then make the clients again on the page of the relay."}}, nil
	case len(clients) == 0:
		return []doctor.Finding{{Status: doctor.Warn, Text: "The relay has no clients, so it serves nobody", Key: "none",
			Fix: "Make a key for each program on the page of the relay, or turn Take requests off."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "The relay serves " + strs.Count(len(clients), "client")}}, nil
}
