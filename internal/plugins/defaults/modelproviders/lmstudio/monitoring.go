package lmstudio

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/loader"
)

type measures struct {
	loader *loader.Loader
}

// registerMonitoring exposes LM Studio load and unload counters.
func registerMonitoring(registry *monitoring.Registry, l *loader.Loader) {
	registry.Register(measures{loader: l})
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.lmstudio.loads", About: "Model load requests sent to LM Studio, by outcome", Unit: "{load}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "outcome", Values: []string{loader.Loaded, loader.Room, loader.Failed,
				loader.Clamped}}},
			Read: func(context.Context) []monitoring.Point {
				loads, _ := m.loader.Tallies()
				return points("outcome", loads)
			}},
		{Name: "icebath.lmstudio.unloads", About: "Models unloaded from LM Studio by icebath, by reason", Unit: "{unload}", Kind: monitoring.Counter,
			Labels: []monitoring.Label{{Name: "reason", Values: []string{loader.Idle, loader.Room, loader.Released}}},
			Read: func(context.Context) []monitoring.Point {
				_, unloads := m.loader.Tallies()
				return points("reason", unloads)
			}},
	}
}

// points converts a label-to-count map into monitoring points.
func points(label string, counts map[string]int) []monitoring.Point {
	var out []monitoring.Point
	for value, n := range counts {
		out = append(out, monitoring.Point{Labels: map[string]string{label: value}, Value: float64(n)})
	}
	return out
}
