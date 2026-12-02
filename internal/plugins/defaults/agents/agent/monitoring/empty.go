package monitoring

import (
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
)

// Name of the event of a reply of the model with nothing in it
const blanked = "icebath.agent.empty"

// What became of such a reply
var blanks = []string{server.BlankPromoted, server.BlankStreamed, server.BlankEarlier, server.BlankNudged, server.BlankPrefilled,
	server.BlankRetried, server.BlankRepeated, server.BlankFallback, server.BlankExhausted}

// What the replies of the model with nothing in them measure: what became of each, told as an event as it happens
type blankReplies struct{}

func blanking(registry *monitoring.Registry, agent *server.Agent) {
	registry.Register(blankReplies{})
	agent.Blanking(func(b server.Blanked) {
		if host := registry.Host(); host != nil {
			cause := monitoring.Cause("")
			if b.Kind == server.BlankExhausted || b.Kind == server.BlankRepeated {
				cause = monitoring.EmptyResponse
			}
			host.Tell(monitoring.Event{Name: blanked, Cause: cause, Labels: map[string]string{"profile": b.Profile, "kind": b.Kind}})
		}
	})
}

func (blankReplies) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.agent.empty.replies", About: "Replies of the model with nothing in them, by what became of each", Unit: "{reply}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "kind", Values: blanks}}, From: blanked},
	}
}

func (blankReplies) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: blanked, About: "The model answered with nothing, and was helped, asked again, replaced or given up on", Severity: monitoring.Warning,
			Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "kind", Values: blanks}}},
	}
}
