package monitoring

import (
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/server"
)

// Event name for empty model replies.
const blanked = "icebath.agent.empty"

// Possible outcomes for an empty model reply.
var blanks = []string{server.BlankPromoted, server.BlankStreamed, server.BlankSilent, server.BlankEarlier, server.BlankNudged,
	server.BlankPrefilled, server.BlankRetried, server.BlankRepeated, server.BlankFallback, server.BlankExhausted}

// Metrics and events tracking empty model replies and their recovery outcomes.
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
		{Name: "icebath.agent.empty.replies", About: "Empty model replies, by outcome", Unit: "{reply}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "kind", Values: blanks}}, From: blanked},
	}
}

func (blankReplies) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: blanked, About: "The model returned an empty reply and triggered recovery, retry, fallback, or failure", Severity: monitoring.Warning,
			Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "kind", Values: blanks}}},
	}
}
