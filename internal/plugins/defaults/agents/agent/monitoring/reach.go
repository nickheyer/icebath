package monitoring

import (
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/reach"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
)

// Name of the event of a pick of a model a person made
const switched = "icebath.agent.model.switch"

// How far a pick reaches
var reaches = []string{reach.Session, reach.Global, reach.Once}

// What the picks of a model measure: each a person made, by how far it reached, told as an event as it happens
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
		{Name: "icebath.agent.model.switches", About: "Models a person picked for a session, for the profile or for one reply", Unit: "{switch}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "reach", Values: reaches}}, From: switched},
	}
}

func (switches) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: switched, About: "A person picked a model for a session, for the profile or for one reply", Severity: monitoring.Info,
			Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "reach", Values: reaches}}},
	}
}
