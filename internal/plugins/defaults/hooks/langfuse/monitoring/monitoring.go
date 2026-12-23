package monitoring

import (
	"context"
	"net/http"
	"strconv"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

// happenings maps Langfuse event kinds to metric event names, built on first use.
var happenings = sync.OnceValue(func() map[string]string {
	return map[string]string{traces.HappenedRefused: "icebath.langfuse.refused", traces.HappenedFailed: "icebath.langfuse.failed",
		traces.HappenedDropped: "icebath.langfuse.dropped"}
})

type measures struct {
	config *config.Config
	traces *traces.Traces
}

// Register registers Langfuse metrics and forwards export failure events to the monitoring host.
func Register(registry *monitoring.Registry, cfg *config.Config, traced *traces.Traces) {
	registry.Register(measures{config: cfg, traces: traced})
	traced.Telling(func(happened traces.Happened) {
		host := registry.Host()
		name, ok := happenings()[happened.Kind]
		if host == nil || !ok {
			return
		}
		event := monitoring.Event{Name: name, Labels: map[string]string{"profile": happened.Profile, "status": strconv.Itoa(happened.Status)},
			Values: map[string]float64{"count": float64(happened.Count)}}
		switch {
		case happened.Status == http.StatusUnauthorized || happened.Status == http.StatusForbidden:
			event.Cause = monitoring.AuthFailed
		case happened.Status == http.StatusTooManyRequests:
			event.Cause = monitoring.RateLimited
		case happened.Status == 0 && happened.Kind == traces.HappenedFailed:
			event.Cause = monitoring.NetworkError
		case happened.Status != 0:
			event.Cause = monitoring.Refused
		}
		host.Tell(event)
	})
}

func (m measures) Happenings() []monitoring.Happening {
	labels := []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "status"}}
	return []monitoring.Happening{
		{Name: "icebath.langfuse.refused", About: "Langfuse rejected project keys or a trace batch", Severity: monitoring.Error, Labels: labels,
			Values: []string{"count"}},
		{Name: "icebath.langfuse.failed", About: "A Langfuse trace export failed and is queued for retry", Severity: monitoring.Warning,
			Labels: labels},
		{Name: "icebath.langfuse.dropped", About: "Trace observations were dropped unsent", Severity: monitoring.Warning, Labels: labels,
			Values: []string{"count"}},
	}
}

// each builds a metric reader for per-profile Langfuse trace counters.
func (m measures) each(read func(counts traces.Counts) float64) func(context.Context) []monitoring.Point {
	return func(context.Context) []monitoring.Point {
		var out []monitoring.Point
		for name, counts := range m.traces.Profiles() {
			out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: read(counts)})
		}
		return out
	}
}

func (m measures) Metrics() []monitoring.Metric {
	labels := []monitoring.Label{{Name: "profile", Opaque: true}}
	return []monitoring.Metric{
		{Name: "icebath.langfuse.on", About: "Whether Langfuse tracing is active per profile", Unit: "1", Kind: monitoring.Gauge,
			Labels: labels, Read: func(context.Context) []monitoring.Point {
				names, err := profile.Names(m.config)
				if err != nil {
					return nil
				}
				out := make([]monitoring.Point, 0, len(names))
				for _, name := range names {
					on := 0.0
					if traces.Of(m.config.In(name)).On {
						on = 1
					}
					out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: on})
				}
				return out
			}},
		{Name: "icebath.langfuse.sent", About: "Trace observations accepted by Langfuse", Unit: "{observation}", Kind: monitoring.Counter,
			Labels: labels, Read: m.each(func(counts traces.Counts) float64 { return float64(counts.Sent) })},
		{Name: "icebath.langfuse.refused", About: "Trace observations rejected by Langfuse", Unit: "{observation}", Kind: monitoring.Counter,
			Labels: labels, Read: m.each(func(counts traces.Counts) float64 { return float64(counts.Refused) })},
		{Name: "icebath.langfuse.dropped", About: "Trace observations dropped unsent", Unit: "{observation}", Kind: monitoring.Counter,
			Labels: labels, Read: m.each(func(counts traces.Counts) float64 { return float64(counts.Dropped) })},
		{Name: "icebath.langfuse.failures", About: "Failed Langfuse export requests", Unit: "{request}", Kind: monitoring.Counter,
			Labels: labels, Read: m.each(func(counts traces.Counts) float64 { return float64(counts.Failures) })},
		{Name: "icebath.langfuse.waiting", About: "Trace observations queued or retrying", Unit: "{observation}", Kind: monitoring.Gauge,
			Labels: labels, Read: m.each(func(counts traces.Counts) float64 { return float64(counts.Waiting + counts.Retrying) })},
		{Name: "icebath.langfuse.open", About: "Currently active traced turns, subagents, and helper calls", Unit: "{observation}", Kind: monitoring.Gauge,
			Read: func(context.Context) []monitoring.Point {
				return []monitoring.Point{{Value: float64(m.traces.Open(""))}}
			}},
	}
}
