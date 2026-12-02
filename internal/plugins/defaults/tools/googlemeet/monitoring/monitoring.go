package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
)

type measures struct {
	calls *meet.Meet
}

// What the calls measure of themselves: the calls this icebath drives, those it joined and left and the lines it wrote down, by profile;
// and the events of a call joined and a call left with why, told as they happen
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
		{Name: "icebath.meet.joined", About: "The Google Meet bot was let into a call", Severity: monitoring.Info,
			Labels: []monitoring.Label{{Name: "profile", Opaque: true}}},
		{Name: "icebath.meet.left", About: "The Google Meet bot left a call, for the reason it gives", Severity: monitoring.Info,
			Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "reason", Values: meet.Reasons}}},
	}
}

// A measure of each profile whose calls this icebath drove, read from the counts of this icebath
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
		{Name: "icebath.meet.active", About: "Google Meet calls this icebath drives now", Unit: "{call}", Kind: monitoring.Gauge,
			Read: func(context.Context) []monitoring.Point {
				return []monitoring.Point{{Value: float64(len(m.calls.Driving()))}}
			}},
		{Name: "icebath.meet.joined", About: "Google Meet calls the bot was let into", Unit: "{call}", Kind: monitoring.Counter, Labels: labels,
			Read: m.each(func(counts meet.Counts) float64 { return float64(counts.Joined) })},
		{Name: "icebath.meet.left", About: "Google Meet calls the bot left", Unit: "{call}", Kind: monitoring.Counter, Labels: labels,
			Read: m.each(func(counts meet.Counts) float64 { return float64(counts.Left) })},
		{Name: "icebath.meet.lines", About: "Lines the Google Meet bot wrote down", Unit: "{line}", Kind: monitoring.Counter, Labels: labels,
			Read: m.each(func(counts meet.Counts) float64 { return float64(counts.Lines) })},
	}
}
