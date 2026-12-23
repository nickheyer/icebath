package monitoring

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/pause"
)

// Pause lifecycle event names.
const (
	engaged = "icebath.pause.engaged"
	lifted  = "icebath.pause.lifted"
)

// Valid scope label values.
var scopes = []string{"all", "profile"}

type measures struct {
	pause *pause.Pause
}

// Register adds pause metrics and lifecycle events to monitoring.
func Register(host *monitoring.Monitoring, ps *pause.Pause) {
	host.Register(measures{pause: ps})
	ps.Telling(func(stop pause.Stop, on bool) {
		name := lifted
		if on {
			name = engaged
		}
		host.Tell(monitoring.Event{Name: name, Labels: map[string]string{"scope": scope(stop)}})
	})
}

// scope returns the metric label value for a stop.
func scope(stop pause.Stop) string {
	if stop.Profile == "" {
		return "all"
	}
	return "profile"
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.pause.paused", About: "Active emergency stops by scope (global or profile)", Unit: "{stop}",
			Kind: monitoring.Gauge, Labels: []monitoring.Label{{Name: "scope", Values: scopes}},
			Read: func(context.Context) []monitoring.Point {
				counts := map[string]int{}
				for _, stop := range m.pause.Stops() {
					counts[scope(stop)]++
				}
				points := make([]monitoring.Point, 0, len(scopes))
				for _, name := range scopes {
					points = append(points, monitoring.Point{Labels: map[string]string{"scope": name}, Value: float64(counts[name])})
				}
				return points
			}},
		{Name: "icebath.pause.stops", About: "Total emergency stops activated by scope", Unit: "{stop}", Kind: monitoring.Counter,
			Labels: []monitoring.Label{{Name: "scope", Values: scopes}}, From: engaged},
	}
}

func (measures) Happenings() []monitoring.Happening {
	labels := []monitoring.Label{{Name: "scope", Values: scopes}}
	return []monitoring.Happening{
		{Name: engaged, About: "Emergency stop activated and automatic work disabled", Severity: monitoring.Warning, Labels: labels},
		{Name: lifted, About: "Emergency stop lifted", Severity: monitoring.Info, Labels: labels},
	}
}
