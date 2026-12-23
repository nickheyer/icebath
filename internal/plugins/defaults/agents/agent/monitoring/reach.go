package monitoring

import (
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/reach"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/server"
)

// Event name for user-initiated model switches.
const switched = "icebath.agent.model.switch"

// Scopes a model switch can apply to.
var reaches = []string{reach.Session, reach.Global, reach.Once}

// Metrics and events tracking user model switches by scope.
type switches struct{}

func switching(registry *monitoring.Registry, agent *server.Agent) {
	registry.Register(switches{})
	agent.Switching(func(s server.Switched) {
		if host := registry.Host(); host != nil {
			host.Tell(monitoring.Event{Name: switched, Labels: map[string]string{"profile": s.Profile, "reach": s.Reach}})
		}
	})
}

func (switches) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.agent.model.switches", About: "User model switches, by scope (session, profile, or next reply)", Unit: "{switch}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "reach", Values: reaches}}, From: switched},
	}
}

func (switches) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: switched, About: "A user selected a model for a session, profile, or single reply", Severity: monitoring.Info,
			Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "reach", Values: reaches}}},
	}
}
