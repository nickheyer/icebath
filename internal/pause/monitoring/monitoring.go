package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/pause"
)

// Kinds of event of the emergency stop
const (
	engaged = "icebath.pause.engaged"
	lifted  = "icebath.pause.lifted"
)

// What a stop holds: every profile, or one
var scopes = []string{"all", "profile"}

type measures struct {
	pause *pause.Pause
}

// What the emergency stop measures and tells of: the stops in force by what they hold, and each stop put in force and lifted as it happens,
// told by the host through the function handed to it here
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

// What the stop holds as a measure labels it
func scope(stop pause.Stop) string {
	if stop.Profile == "" {
		return "all"
	}
	return "profile"
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.pause.paused", About: "Stops in force, by what they hold: all of icebath or one profile", Unit: "{stop}",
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
		{Name: "icebath.pause.stops", About: "Stops put in force, by what they hold", Unit: "{stop}", Kind: monitoring.Counter,
			Labels: []monitoring.Label{{Name: "scope", Values: scopes}}, From: engaged},
	}
}

func (measures) Happenings() []monitoring.Happening {
	labels := []monitoring.Label{{Name: "scope", Values: scopes}}
	return []monitoring.Happening{
		{Name: engaged, About: "A person paused icebath: nothing starts on its own", Severity: monitoring.Warning, Labels: labels},
		{Name: lifted, About: "A person lifted a stop of icebath", Severity: monitoring.Info, Labels: labels},
	}
}
