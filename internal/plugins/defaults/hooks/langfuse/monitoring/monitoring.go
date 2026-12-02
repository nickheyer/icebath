package monitoring

import (
	"context"
	"net/http"
	"strconv"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

// Happenings of the traces, by the kind the traces tell
var happenings = map[string]string{traces.HappenedRefused: "icebath.langfuse.refused", traces.HappenedFailed: "icebath.langfuse.failed",
	traces.HappenedDropped: "icebath.langfuse.dropped"}

type measures struct {
	config *config.Config
	traces *traces.Traces
}

// What the traces measure of themselves: the profiles that send them, what Langfuse took, refused and what was dropped, what waits and
// what is open; and the events of keys refused, sends failed and observations dropped, told as they happen
func Register(registry *monitoring.Registry, cfg *config.Config, traced *traces.Traces) {
	registry.Register(measures{config: cfg, traces: traced})
	traced.Telling(func(happened traces.Happened) {
		host := registry.Host()
		name, ok := happenings[happened.Kind]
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
		{Name: "icebath.langfuse.refused", About: "Langfuse refused the keys or a batch of traces", Severity: monitoring.Error, Labels: labels,
			Values: []string{"count"}},
		{Name: "icebath.langfuse.failed", About: "A send of traces to Langfuse failed and waits to be tried again", Severity: monitoring.Warning,
			Labels: labels},
		{Name: "icebath.langfuse.dropped", About: "Observations of traces were dropped unsent", Severity: monitoring.Warning, Labels: labels,
			Values: []string{"count"}},
	}
}

// A measure of each profile that sent or tried to send traces, read from the counts of this icebath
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
		{Name: "icebath.langfuse.on", About: "Whether each profile sends the traces of its sessions to Langfuse", Unit: "1", Kind: monitoring.Gauge,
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
		{Name: "icebath.langfuse.sent", About: "Observations of traces Langfuse took", Unit: "{observation}", Kind: monitoring.Counter,
			Labels: labels, Read: m.each(func(counts traces.Counts) float64 { return float64(counts.Sent) })},
		{Name: "icebath.langfuse.refused", About: "Observations of traces Langfuse refused", Unit: "{observation}", Kind: monitoring.Counter,
			Labels: labels, Read: m.each(func(counts traces.Counts) float64 { return float64(counts.Refused) })},
		{Name: "icebath.langfuse.dropped", About: "Observations of traces dropped unsent", Unit: "{observation}", Kind: monitoring.Counter,
			Labels: labels, Read: m.each(func(counts traces.Counts) float64 { return float64(counts.Dropped) })},
		{Name: "icebath.langfuse.failures", About: "Sends of traces to Langfuse that failed", Unit: "{request}", Kind: monitoring.Counter,
			Labels: labels, Read: m.each(func(counts traces.Counts) float64 { return float64(counts.Failures) })},
		{Name: "icebath.langfuse.waiting", About: "Observations of traces waiting to be sent", Unit: "{observation}", Kind: monitoring.Gauge,
			Labels: labels, Read: m.each(func(counts traces.Counts) float64 { return float64(counts.Waiting + counts.Retrying) })},
		{Name: "icebath.langfuse.open", About: "Turns, subagents and helper calls being traced now", Unit: "{observation}", Kind: monitoring.Gauge,
			Read: func(context.Context) []monitoring.Point {
				return []monitoring.Point{{Value: float64(m.traces.Open())}}
			}},
	}
}
