package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
)

type measures struct {
	auxiliary *auxiliary.Auxiliary
}

// What the helper models measure of their calls: the calls that answered, the tokens they took and what they cost, by profile and task
func Register(host *monitoring.Monitoring, ax *auxiliary.Auxiliary) {
	host.Register(measures{auxiliary: ax})
}

func (m measures) Metrics() []monitoring.Metric {
	tasked := []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "task", Opaque: true}}
	return []monitoring.Metric{
		{Name: "icebath.auxiliary.calls", About: "Calls of helper models that answered, by task", Unit: "{call}", Kind: monitoring.Counter,
			Labels: tasked, Read: m.each(func(spent auxiliary.Spent) []float64 { return []float64{float64(spent.Calls)} }, "")},
		{Name: "icebath.auxiliary.tokens", About: "Tokens the calls of helper models took, by task and direction", Unit: "{token}",
			Kind: monitoring.Counter, Labels: append(tasked[:2:2], monitoring.Label{Name: "direction", Values: []string{"input", "output"}}),
			Read: m.each(func(spent auxiliary.Spent) []float64 {
				return []float64{float64(spent.Usage.Prompt()), float64(spent.Usage.Output)}
			}, "direction", "input", "output")},
		{Name: "icebath.auxiliary.cost", About: "Dollars the calls of helper models whose price is known cost, by task", Unit: "{USD}",
			Kind: monitoring.Counter, Labels: tasked, Read: m.each(func(spent auxiliary.Spent) []float64 { return []float64{spent.USD} }, "")},
	}
}

// Points of a measure read from the tallies of the calls: one value for each profile and task, or one for each value of the label named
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
