package monitoring

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
)

type measures struct {
	calls *meet.Meet
}

// Register registers Google Meet call metrics and lifecycle events with the monitoring registry.
func Register(registry *monitoring.Registry, calls *meet.Meet) {
	registry.Register(measures{calls: calls})
	calls.Telling(func(happened meet.Happened) {
		host := registry.Host()
		if host == nil || happened.Kind == meet.HappenedCaption {
			return
		}
		event := monitoring.Event{Name: "icebath.meet." + happened.Kind, Labels: map[string]string{"profile": happened.Profile}}
		if happened.Kind == meet.HappenedLeft {
			event.Labels["reason"] = happened.Reason
			if happened.Reason == meet.ReasonFailed || happened.Reason == meet.ReasonPageLost {
				event.Cause = monitoring.Refused
			}
		}
		host.Tell(event)
	})
}

func (m measures) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: "icebath.meet.joined", About: "Google Meet bot was admitted to a call", Severity: monitoring.Info,
			Labels: []monitoring.Label{{Name: "profile", Opaque: true}}},
		{Name: "icebath.meet.left", About: "Google Meet bot left a call with termination reason", Severity: monitoring.Info,
			Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "reason", Values: meet.Reasons}}},
	}
}

// Builds a per-profile metric reader from local process call counters.
func (m measures) each(read func(counts meet.Counts) float64) func(context.Context) []monitoring.Point {
	return func(context.Context) []monitoring.Point {
		var out []monitoring.Point
		for name, counts := range m.calls.Counted() {
			out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: read(counts)})
		}
		return out
	}
}

func (m measures) Metrics() []monitoring.Metric {
	labels := []monitoring.Label{{Name: "profile", Opaque: true}}
	return []monitoring.Metric{
		{Name: "icebath.meet.active", About: "Active Google Meet calls driven by this process", Unit: "{call}", Kind: monitoring.Gauge,
			Read: func(context.Context) []monitoring.Point {
				return []monitoring.Point{{Value: float64(len(m.calls.Driving()))}}
			}},
		{Name: "icebath.meet.joined", About: "Total Google Meet calls the bot joined", Unit: "{call}", Kind: monitoring.Counter, Labels: labels,
			Read: m.each(func(counts meet.Counts) float64 { return float64(counts.Joined) })},
		{Name: "icebath.meet.left", About: "Total Google Meet calls the bot left", Unit: "{call}", Kind: monitoring.Counter, Labels: labels,
			Read: m.each(func(counts meet.Counts) float64 { return float64(counts.Left) })},
		{Name: "icebath.meet.lines", About: "Total transcript lines written by the Google Meet bot", Unit: "{line}", Kind: monitoring.Counter, Labels: labels,
			Read: m.each(func(counts meet.Counts) float64 { return float64(counts.Lines) })},
	}
}
