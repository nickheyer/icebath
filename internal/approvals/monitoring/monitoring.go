package monitoring

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
)

type measures struct {
	approvals *approvals.Approvals
}

// Event name emitted when an approval transport request finishes.
const transported = "icebath.approvals.transported"

// Register adds approval metrics and records completed transport requests.
func Register(host *monitoring.Monitoring, ap *approvals.Approvals) {
	host.Register(measures{approvals: ap})
	ap.Transported(func(transport, outcome string) {
		host.Tell(monitoring.Event{Name: transported, Labels: map[string]string{"transport": transport, "outcome": outcome}})
	})
}

func (measures) Happenings() []monitoring.Happening {
	return []monitoring.Happening{{Name: transported, About: "Approval request completed via transport",
		Severity: monitoring.Info, Labels: []monitoring.Label{{Name: "transport", Opaque: true}, {Name: "outcome", Values: approvals.Outcomes}}}}
}

func (m measures) Metrics() []monitoring.Metric {
	waiting := func(ctx context.Context) map[string][]approvals.Prompt {
		return monitoring.Shared(ctx, "approvals.waiting", m.approvals.Waiting)
	}
	return []monitoring.Metric{
		{Name: "icebath.approvals.waiting", About: "Pending approval requests", Unit: "{approval}", Kind: monitoring.Gauge,
			Read: func(ctx context.Context) []monitoring.Point {
				total := 0
				for _, prompts := range waiting(ctx) {
					total += len(prompts)
				}
				return []monitoring.Point{{Value: float64(total)}}
			}},
		{Name: "icebath.approvals.transports", About: "Approval requests sent via transport by outcome", Unit: "{request}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "transport", Opaque: true}, {Name: "outcome", Values: approvals.Outcomes}},
			From: transported},
		{Name: "icebath.approvals.sessions", About: "Sessions waiting for user approval", Unit: "{session}",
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
