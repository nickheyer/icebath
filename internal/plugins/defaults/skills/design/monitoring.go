package design

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/packs"
)

type measures struct {
	packs *packs.Packs
}

// registerMonitoring registers metrics for design skill write checks.
func registerMonitoring(registry *monitoring.Registry, p *packs.Packs) {
	registry.Register(measures{packs: p})
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{{Name: "icebath.design.checks", About: "Executions of design skill checks on agent-written files",
		Unit: "{run}", Kind: monitoring.Counter,
		Labels: []monitoring.Label{{Name: "check", Values: []string{packs.ImpeccableEdit, packs.ImpeccableStop, packs.HallmarkLint}},
			{Name: "outcome", Values: []string{packs.Found, packs.Clean, packs.Held, packs.Failed}}},
		Read: func(context.Context) []monitoring.Point {
			var out []monitoring.Point
			for _, t := range m.packs.Tallies() {
				out = append(out, monitoring.Point{Labels: map[string]string{"check": t.Check, "outcome": t.Outcome}, Value: float64(t.Count)})
			}
			return out
		}}}
}
