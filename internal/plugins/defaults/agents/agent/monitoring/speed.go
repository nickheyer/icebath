package monitoring

import (
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
)

// Name of the event of a model request that asked for a faster tier
const sped = "icebath.agent.fast"

var (
	// Faster tiers a request asks for, and how it was served
	tiers  = []string{agentconfig.SpeedFast, agentconfig.SpeedUltrafast}
	served = []string{server.SpeedServed, server.SpeedStandard, server.SpeedRefused}
)

// What the faster tiers measure: each model request that asked for one, by the tier and how it was served, told as an event as it happens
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
		{Name: "icebath.agent.fast.requests", About: "Model requests that asked for a faster tier, by the tier and how they were served",
			Unit: "{request}", Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "tier", Values: tiers},
				{Name: "outcome", Values: served}}, From: sped},
	}
}

func (speeds) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: sped, About: "A model request asked for a faster tier, at a higher price", Severity: monitoring.Info,
			Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "tier", Values: tiers}, {Name: "outcome", Values: served}}},
	}
}
