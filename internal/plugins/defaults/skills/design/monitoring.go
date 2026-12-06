package design

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/packs"
)

type measures struct {
	packs *packs.Packs
}

// What the design packs measure of themselves: the runs of their checks of what the agent writes, and how each went
func registerMonitoring(registry *monitoring.Registry, p *packs.Packs) {
	registry.Register(measures{packs: p})
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{{Name: "icebath.design.checks", About: "Runs of the checks of the design skills on what the agent writes",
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
