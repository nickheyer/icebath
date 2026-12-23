package monitoring

import (
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/server"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Event name for fast-tier model requests.
const sped = "icebath.agent.fast"

var (
	// Fast-tier labels and request outcomes.
	tiers  = []string{provider.SpeedFast, provider.SpeedUltrafast}
	served = []string{server.SpeedServed, server.SpeedStandard, server.SpeedRefused}
)

// Metrics and events tracking fast-tier model requests and outcomes.
type speeds struct{}

func speeding(registry *monitoring.Registry, agent *server.Agent) {
	registry.Register(speeds{})
	agent.Speeding(func(s server.Sped) {
		if host := registry.Host(); host != nil {
			cause := monitoring.Cause("")
			if s.Outcome == server.SpeedRefused {
				cause = monitoring.Refused
			}
			host.Tell(monitoring.Event{Name: sped, Cause: cause, Labels: map[string]string{"profile": s.Profile, "tier": s.Tier,
				"outcome": s.Outcome}})
		}
	})
}

func (speeds) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.agent.fast.requests", About: "Fast-tier model requests, by requested tier and outcome",
			Unit: "{request}", Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "tier", Values: tiers},
				{Name: "outcome", Values: served}}, From: sped},
	}
}

func (speeds) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: sped, About: "A model request selected a higher-cost fast tier", Severity: monitoring.Info,
			Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "tier", Values: tiers}, {Name: "outcome", Values: served}}},
	}
}
