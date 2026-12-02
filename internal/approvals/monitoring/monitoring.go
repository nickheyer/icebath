package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
)

type measures struct {
	approvals *approvals.Approvals
}

// Happening of each request put through an approval transport, as it ended
const transported = "icebath.approvals.transported"

// What the approvals measure: the questions the agent waits on a person to answer, the sessions that wait on them, and what came of each
// request put through a transport, which the approvals tell as it ends
func Register(host *monitoring.Monitoring, ap *approvals.Approvals) {
	host.Register(measures{approvals: ap})
	ap.Transported(func(transport, outcome string) {
		host.Tell(monitoring.Event{Name: transported, Labels: map[string]string{"transport": transport, "outcome": outcome}})
	})
}

func (measures) Happenings() []monitoring.Happening {
	return []monitoring.Happening{{Name: transported, About: "A request for approval went through a transport and ended",
		Severity: monitoring.Info, Labels: []monitoring.Label{{Name: "transport", Opaque: true}, {Name: "outcome", Values: approvals.Outcomes}}}}
}

func (m measures) Metrics() []monitoring.Metric {
	waiting := func(ctx context.Context) map[string][]approvals.Prompt {
		return monitoring.Shared(ctx, "approvals.waiting", m.approvals.Waiting)
	}
	return []monitoring.Metric{
		{Name: "icebath.approvals.waiting", About: "Approvals the agent waits on a person to answer", Unit: "{approval}", Kind: monitoring.Gauge,
			Read: func(ctx context.Context) []monitoring.Point {
				total := 0
				for _, prompts := range waiting(ctx) {
					total += len(prompts)
				}
				return []monitoring.Point{{Value: float64(total)}}
			}},
		{Name: "icebath.approvals.transports", About: "Requests for approval put through a transport, by how each ended", Unit: "{request}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "transport", Opaque: true}, {Name: "outcome", Values: approvals.Outcomes}},
			From: transported},
		{Name: "icebath.approvals.sessions", About: "Sessions that wait on a person to answer an approval", Unit: "{session}",
			Kind: monitoring.Gauge, Read: func(ctx context.Context) []monitoring.Point {
				sessions := 0
				for _, prompts := range waiting(ctx) {
					if len(prompts) > 0 {
						sessions++
					}
				}
				return []monitoring.Point{{Value: float64(sessions)}}
			}},
	}
}
