package monitoring

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
)

type measures struct {
	teams *pipeline.Pipeline
}

// Register registers Teams pipeline metrics and failure/subscription-loss events.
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
		{Name: "icebath.teams_pipeline.failed", About: "A Teams meeting job failed permanently", Severity: monitoring.Error, Labels: labels},
		{Name: "icebath.teams_pipeline.lost", About: "Microsoft Graph removed a Teams meeting subscription", Severity: monitoring.Warning,
			Labels: labels},
	}
}

// each emits per-profile metric points from in-memory pipeline counters.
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
		counter("icebath.teams_pipeline.notified", "Teams meeting notifications received", "{notification}",
			func(c pipeline.Counts) float64 { return float64(c.Notified) }),
		counter("icebath.teams_pipeline.completed", "Teams meetings summarized", "{meeting}",
			func(c pipeline.Counts) float64 { return float64(c.Completed) }),
		counter("icebath.teams_pipeline.failed", "Teams meetings failed permanently", "{meeting}",
			func(c pipeline.Counts) float64 { return float64(c.Failed) }),
		counter("icebath.teams_pipeline.retried", "Teams meetings scheduled for retry", "{meeting}",
			func(c pipeline.Counts) float64 { return float64(c.Retrying) }),
		counter("icebath.teams_pipeline.delivered", "Teams meeting summary deliveries succeeded", "{delivery}",
			func(c pipeline.Counts) float64 { return float64(c.Delivered) }),
		counter("icebath.teams_pipeline.undelivered", "Teams meeting summary deliveries failed", "{delivery}",
			func(c pipeline.Counts) float64 { return float64(c.Undelivered) }),
	}
}
