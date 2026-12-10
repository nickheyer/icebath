package monitoring

import (
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
)

// Name of the event of a reply whose request was weighed against the request answered before it
const diverged = "icebath.agent.cache.divergence"

// Where a request stopped extending the request answered before it: nowhere, nothing to compare with, a shorter request, or the kind of the
// first piece it no longer carried
var pieces = []string{"none", "unknown", "truncated", "model", "tools", "system", "user", "assistant", "tool", "other"}

// What the prompt caches measure: where each reply's request stopped extending the one answered before it, told as an event as it happens,
// so a cache read that came back cold is put down to a changed prompt or to the provider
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
		{Name: "icebath.agent.cache.divergences", About: "Model replies by where their request stopped extending the one answered before it",
			Unit: "{reply}", Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "piece", Values: pieces}},
			From: diverged},
	}
}

func (divergences) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: diverged, About: "A model reply came back, and its request was weighed against the one answered before it", Severity: monitoring.Info,
			Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "piece", Values: pieces}}},
	}
}
