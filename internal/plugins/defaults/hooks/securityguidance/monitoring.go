package securityguidance

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/guidance"
)

type measures struct {
	guidance *guidance.Guidance
}

// registerMonitoring exports match counts by rule and outcome.
func registerMonitoring(registry *monitoring.Registry, g *guidance.Guidance) {
	registry.Register(measures{guidance: g})
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{{Name: "icebath.security_guidance.matches", About: "Agent writes matched by dangerous code patterns",
		Unit: "{write}", Kind: monitoring.Counter,
		Labels: []monitoring.Label{{Name: "rule", Values: guidance.Names()}, {Name: "outcome", Values: []string{guidance.Warned, guidance.Refused}}},
		Read: func(context.Context) []monitoring.Point {
			var out []monitoring.Point
			for _, t := range m.guidance.Tallies() {
				out = append(out, monitoring.Point{Labels: map[string]string{"rule": t.Rule, "outcome": t.Outcome}, Value: float64(t.Count)})
			}
			return out
		}}}
}
