package monitoring

import (
	"context"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	relayserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/relay/server"
)

// served is the monitoring event name for relay requests.
const served = "icebath.relay.request"

// Allowed label values for relay metrics.
var (
	dialects = []string{"chat", "responses", "messages", "models"}
	outcomes = []string{"ok", "refused", "denied", "failed"}
	kinds    = []string{"input", "output", "cache_read", "reasoning"}
)

type measures struct {
	relay *relayserver.Relay
	mu    sync.Mutex
	// Cumulative token counts keyed by [profile, kind].
	tokens map[[2]string]float64
}

// Register registers relay metrics and subscribes to request-completion events.
func Register(registry *monitoring.Registry, relay *relayserver.Relay) {
	m := &measures{relay: relay, tokens: map[[2]string]float64{}}
	registry.Register(m)
	relay.Telling(func(done relayserver.Served) {
		if used := done.Usage; used != nil {
			m.mu.Lock()
			m.tokens[[2]string{done.Profile, "input"}] += float64(used.Input)
			m.tokens[[2]string{done.Profile, "output"}] += float64(used.Output)
			m.tokens[[2]string{done.Profile, "cache_read"}] += float64(used.CacheRead)
			m.tokens[[2]string{done.Profile, "reasoning"}] += float64(used.Reasoning)
			m.mu.Unlock()
		}
		if host := registry.Host(); host != nil {
			host.Tell(monitoring.Event{Name: served, Labels: map[string]string{"profile": done.Profile, "dialect": done.Dialect,
				"outcome": done.Outcome}, Values: map[string]float64{"duration": done.Seconds}})
		}
	})
}

func (m *measures) Metrics() []monitoring.Metric {
	profile := monitoring.Label{Name: "profile", Opaque: true}
	dialect := monitoring.Label{Name: "dialect", Values: dialects}
	outcome := monitoring.Label{Name: "outcome", Values: outcomes}
	return []monitoring.Metric{
		{Name: "icebath.relay.listening", About: "Number of profiles actively running a relay listener", Unit: "{profile}", Kind: monitoring.Gauge,
			Read: func(context.Context) []monitoring.Point {
				return []monitoring.Point{{Value: float64(m.relay.Listening())}}
			}},
		{Name: "icebath.relay.requests", About: "Total requests handled by the relay, by dialect and outcome", Unit: "{request}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{profile, dialect, outcome}, From: served},
		{Name: "icebath.relay.request.duration", About: "Latency distribution of requests handled by the relay", Unit: "s", Kind: monitoring.Histogram,
			Labels: []monitoring.Label{dialect, outcome}, From: served, Value: "duration"},
		{Name: "icebath.relay.tokens", About: "Total tokens processed by the relay, by token kind", Unit: "{token}", Kind: monitoring.Counter,
			Labels: []monitoring.Label{profile, {Name: "kind", Values: kinds}}, Read: func(context.Context) []monitoring.Point {
				m.mu.Lock()
				defer m.mu.Unlock()
				out := make([]monitoring.Point, 0, len(m.tokens))
				for key, count := range m.tokens {
					out = append(out, monitoring.Point{Labels: map[string]string{"profile": key[0], "kind": key[1]}, Value: count})
				}
				return out
			}},
	}
}

func (*measures) Happenings() []monitoring.Happening {
	return []monitoring.Happening{{Name: served, About: "A request was handled by the relay", Severity: monitoring.Info,
		Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "dialect", Values: dialects}, {Name: "outcome", Values: outcomes}},
		Values: []string{"duration"}}}
}
