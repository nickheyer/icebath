package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
)

type measures struct {
	teams *pipeline.Pipeline
}

// What the summaries of Teams meetings measure: notifications taken, meetings summarized, failed and waiting, summaries delivered and not,
// by profile; and the events of a meeting failed and a subscription lost, told as they happen. Notifications refused for their secret are
// Microsoft Graph's to measure, as its receiver refuses them before they are any feature's
func Register(registry *monitoring.Registry, teams *pipeline.Pipeline) {
	registry.Register(measures{teams: teams})
	teams.Telling(func(happened pipeline.Happened) {
		host := registry.Host()
		if host == nil {
			return
		}
		event := monitoring.Event{Labels: map[string]string{"profile": happened.Profile}}
		switch happened.Kind {
		case pipeline.HappenedFailed:
			event.Name = "icebath.teams_pipeline.failed"
		case pipeline.HappenedLost:
			event.Name = "icebath.teams_pipeline.lost"
		default:
			return
		}
		host.Tell(event)
	})
}

func (m measures) Happenings() []monitoring.Happening {
	labels := []monitoring.Label{{Name: "profile", Opaque: true}}
	return []monitoring.Happening{
		{Name: "icebath.teams_pipeline.failed", About: "A Teams meeting was given up without a summary", Severity: monitoring.Error, Labels: labels},
		{Name: "icebath.teams_pipeline.lost", About: "Microsoft removed a subscription of Teams meetings", Severity: monitoring.Warning,
			Labels: labels},
	}
}

// A measure of each profile, read from the counts of this icebath
func (m measures) each(read func(counts pipeline.Counts) float64) func(context.Context) []monitoring.Point {
	return func(context.Context) []monitoring.Point {
		var out []monitoring.Point
		for name, counts := range m.teams.Counted() {
			out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: read(counts)})
		}
		return out
	}
}

func (m measures) Metrics() []monitoring.Metric {
	labels := []monitoring.Label{{Name: "profile", Opaque: true}}
	counter := func(name, about, unit string, read func(counts pipeline.Counts) float64) monitoring.Metric {
		return monitoring.Metric{Name: name, About: about, Unit: unit, Kind: monitoring.Counter, Labels: labels, Read: m.each(read)}
	}
	return []monitoring.Metric{
		counter("icebath.teams_pipeline.notified", "Notifications of Teams meetings taken", "{notification}",
			func(c pipeline.Counts) float64 { return float64(c.Notified) }),
		counter("icebath.teams_pipeline.completed", "Teams meetings summarized", "{meeting}",
			func(c pipeline.Counts) float64 { return float64(c.Completed) }),
		counter("icebath.teams_pipeline.failed", "Teams meetings given up", "{meeting}", func(c pipeline.Counts) float64 { return float64(c.Failed) }),
		counter("icebath.teams_pipeline.retried", "Teams meetings left to be tried again", "{meeting}",
			func(c pipeline.Counts) float64 { return float64(c.Retrying) }),
		counter("icebath.teams_pipeline.delivered", "Summaries of Teams meetings a place took", "{delivery}",
			func(c pipeline.Counts) float64 { return float64(c.Delivered) }),
		counter("icebath.teams_pipeline.undelivered", "Summaries of Teams meetings a place did not take", "{delivery}",
			func(c pipeline.Counts) float64 { return float64(c.Undelivered) }),
	}
}
