package monitoring

import (
	"context"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/monitoring"
	relayserver "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/server"
)

// Name of the event of a request the relay served
const served = "icebath.relay.request"

// Ways a client asks, and how a request ends
var (
	dialects = []string{"chat", "responses", "messages", "models"}
	outcomes = []string{"ok", "refused", "denied", "failed"}
	kinds    = []string{"input", "output", "cache_read", "reasoning"}
)

type measures struct {
	relay *relayserver.Relay
	mu    sync.Mutex
	// Tokens the requests served took, by profile and kind
	tokens map[[2]string]float64
}

// What the relay measures of itself: the requests it served by dialect and outcome and how long each took, and the tokens they took;
// each request as it ends is told as an event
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
		{Name: "icebath.relay.listening", About: "Profiles whose relay takes requests in this icebath", Unit: "{profile}", Kind: monitoring.Gauge,
			Read: func(context.Context) []monitoring.Point {
				return []monitoring.Point{{Value: float64(m.relay.Listening())}}
			}},
		{Name: "icebath.relay.requests", About: "Requests the relay served, by how they asked and how they ended", Unit: "{request}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{profile, dialect, outcome}, From: served},
		{Name: "icebath.relay.request.duration", About: "How long the requests the relay served took", Unit: "s", Kind: monitoring.Histogram,
			Labels: []monitoring.Label{dialect, outcome}, From: served, Value: "duration"},
		{Name: "icebath.relay.tokens", About: "Tokens the requests the relay served took, by kind", Unit: "{token}", Kind: monitoring.Counter,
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
	return []monitoring.Happening{{Name: served, About: "The relay served a request", Severity: monitoring.Info,
		Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "dialect", Values: dialects}, {Name: "outcome", Values: outcomes}},
		Values: []string{"duration"}}}
}
