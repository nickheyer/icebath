package monitoring

import (
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/server"
)

// Event name for cache prefix divergence checks.
const diverged = "icebath.agent.cache.divergence"

// Cache prefix divergence points: none, unknown, truncated, or the first differing request section.
var pieces = []string{"none", "unknown", "truncated", "model", "tools", "system", "user", "assistant", "tool", "other"}

// Metrics and events tracking where each request diverged from the prior request's prompt cache prefix.
type divergences struct{}

func diverging(registry *monitoring.Registry, agent *server.Agent) {
	registry.Register(divergences{})
	agent.Diverging(func(d server.Diverged) {
		if host := registry.Host(); host != nil {
			host.Tell(monitoring.Event{Name: diverged, Labels: map[string]string{"profile": d.Profile, "piece": d.Piece}})
		}
	})
}

func (divergences) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.agent.cache.divergences", About: "Model replies grouped by where their request diverged from the prior request",
			Unit: "{reply}", Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "piece", Values: pieces}},
			From: diverged},
	}
}

func (divergences) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: diverged, About: "A model reply completed and its request prefix was compared against the previous request", Severity: monitoring.Info,
			Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "piece", Values: pieces}}},
	}
}
