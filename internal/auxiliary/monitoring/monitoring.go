package monitoring

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
)

type measures struct {
	auxiliary *auxiliary.Auxiliary
}

// Register attaches auxiliary call count, token, and cost metrics to the monitoring host.
func Register(host *monitoring.Monitoring, ax *auxiliary.Auxiliary) {
	host.Register(measures{auxiliary: ax})
}

func (m measures) Metrics() []monitoring.Metric {
	tasked := []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "task", Opaque: true}}
	return []monitoring.Metric{
		{Name: "icebath.auxiliary.calls", About: "Completed helper model calls by task", Unit: "{call}", Kind: monitoring.Counter,
			Labels: tasked, Read: m.each(func(spent auxiliary.Spent) []float64 { return []float64{float64(spent.Calls)} }, "")},
		{Name: "icebath.auxiliary.tokens", About: "Tokens used by helper model calls by task and direction", Unit: "{token}",
			Kind: monitoring.Counter, Labels: append(tasked[:2:2], monitoring.Label{Name: "direction", Values: []string{"input", "output"}}),
			Read: m.each(func(spent auxiliary.Spent) []float64 {
				return []float64{float64(spent.Usage.Prompt()), float64(spent.Usage.Output)}
			}, "direction", "input", "output")},
		{Name: "icebath.auxiliary.cost", About: "Estimated USD cost of priced helper model calls by task", Unit: "{USD}",
			Kind: monitoring.Counter, Labels: tasked, Read: m.each(func(spent auxiliary.Spent) []float64 { return []float64{spent.USD} }, "")},
	}
}

// each builds a metric reader over Tallied() entries, expanding multi-value readings across label values.
func (m measures) each(read func(spent auxiliary.Spent) []float64, label string, values ...string) func(ctx context.Context) []monitoring.Point {
	return func(context.Context) []monitoring.Point {
		var points []monitoring.Point
		for profile, tasks := range m.auxiliary.Tallied() {
			for _, spent := range tasks {
				for i, value := range read(spent) {
					labels := map[string]string{"profile": profile, "task": spent.Task}
					if label != "" && i < len(values) {
						labels[label] = values[i]
					}
					points = append(points, monitoring.Point{Labels: labels, Value: value})
				}
			}
		}
		return points
	}
}
