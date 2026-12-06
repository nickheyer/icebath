package lmstudio

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/loader"
)

type measures struct {
	loader *loader.Loader
}

// What the loads of LM Studio's models measure: the loads icebath asked for and what came of them, and the models it unloaded and why
func registerMonitoring(registry *monitoring.Registry, l *loader.Loader) {
	registry.Register(measures{loader: l})
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.lmstudio.loads", About: "Loads of models icebath asked of LM Studio, by what came of them", Unit: "{load}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "outcome", Values: []string{loader.Loaded, loader.Room, loader.Failed,
				loader.Clamped}}},
			Read: func(context.Context) []monitoring.Point {
				loads, _ := m.loader.Tallies()
				return points("outcome", loads)
			}},
		{Name: "icebath.lmstudio.unloads", About: "Models icebath had LM Studio unload, by why", Unit: "{unload}", Kind: monitoring.Counter,
			Labels: []monitoring.Label{{Name: "reason", Values: []string{loader.Idle, loader.Room, loader.Released}}},
			Read: func(context.Context) []monitoring.Point {
				_, unloads := m.loader.Tallies()
				return points("reason", unloads)
			}},
	}
}

// The counts as points, each under the label of the name
func points(label string, counts map[string]int) []monitoring.Point {
	var out []monitoring.Point
	for value, n := range counts {
		out = append(out, monitoring.Point{Labels: map[string]string{label: value}, Value: float64(n)})
	}
	return out
}
