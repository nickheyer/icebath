package monitoring

import (
	"context"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/batch/server"
)

// Batch row event names.
const (
	ended  = "icebath.batch.row.ended"
	failed = "icebath.batch.row.failed"
)

// Terminal states for a batch row.
var states = []string{"done", "discarded", "failed", "stopped"}

// Token categories tracked per row.
var kinds = []string{"input", "output", "cache_read", "reasoning"}

type measures struct {
	batches *server.Batches
	mu      sync.Mutex
	// Cumulative token counts by profile and kind, and cost by profile.
	tokens map[[2]string]float64
	money  map[string]float64
}

// Register adds batch metrics and subscribes to row completion events.
func Register(registry *monitoring.Registry, batches *server.Batches) {
	m := &measures{batches: batches, tokens: map[[2]string]float64{}, money: map[string]float64{}}
	registry.Register(m)
	batches.Telling(func(o server.Outcome) { m.record(registry.Host(), o) })
}

// record updates batch counters and emits row completion events.
func (m *measures) record(host *monitoring.Monitoring, o server.Outcome) {
	m.mu.Lock()
	m.tokens[[2]string{o.Profile, "input"}] += float64(o.Usage.Input)
	m.tokens[[2]string{o.Profile, "output"}] += float64(o.Usage.Output)
	m.tokens[[2]string{o.Profile, "cache_read"}] += float64(o.Usage.CacheRead)
	m.tokens[[2]string{o.Profile, "reasoning"}] += float64(o.Usage.Reasoning)
	m.money[o.Profile] += o.Usage.Cost
	m.mu.Unlock()
	if host == nil {
		return
	}
	event := monitoring.Event{Name: ended, Labels: map[string]string{"profile": o.Profile, "status": o.State},
		Values: map[string]float64{"duration": o.Seconds, "tokens": float64(o.Usage.Input + o.Usage.Output)}}
	host.Tell(event)
	if o.State == "failed" {
		event.Name = failed
		host.Tell(event)
	}
}

func (m *measures) Metrics() []monitoring.Metric {
	profile := monitoring.Label{Name: "profile", Opaque: true}
	status := monitoring.Label{Name: "status", Values: states}
	return []monitoring.Metric{
		{Name: "icebath.batch.running", About: "Batches currently running", Unit: "{batch}", Kind: monitoring.Gauge,
			Read: func(context.Context) []monitoring.Point {
				batches, _ := m.batches.Going()
				return []monitoring.Point{{Value: float64(batches)}}
			}},
		{Name: "icebath.batch.rows.running", About: "Batch rows currently running", Unit: "{row}", Kind: monitoring.Gauge,
			Read: func(context.Context) []monitoring.Point {
				_, rows := m.batches.Going()
				return []monitoring.Point{{Value: float64(rows)}}
			}},
		{Name: "icebath.batch.rows", About: "Finished batch rows, by outcome", Unit: "{row}", Kind: monitoring.Counter,
			Labels: []monitoring.Label{profile, status}, From: ended},
		{Name: "icebath.batch.row.duration", About: "Duration of batch row runs", Unit: "s", Kind: monitoring.Histogram,
			Labels: []monitoring.Label{status}, From: ended, Value: "duration"},
		{Name: "icebath.batch.tokens", About: "Tokens consumed by batch rows, by kind", Unit: "{token}", Kind: monitoring.Counter,
			Labels: []monitoring.Label{profile, {Name: "kind", Values: kinds}}, Read: func(context.Context) []monitoring.Point {
				m.mu.Lock()
				defer m.mu.Unlock()
				out := make([]monitoring.Point, 0, len(m.tokens))
				for key, count := range m.tokens {
					out = append(out, monitoring.Point{Labels: map[string]string{"profile": key[0], "kind": key[1]}, Value: count})
				}
				return out
			}},
		{Name: "icebath.batch.cost", About: "Estimated or actual USD cost of batch rows", Unit: "{USD}", Kind: monitoring.Counter,
			Labels: []monitoring.Label{profile}, Read: func(context.Context) []monitoring.Point {
				m.mu.Lock()
				defer m.mu.Unlock()
				out := make([]monitoring.Point, 0, len(m.money))
				for name, dollars := range m.money {
					out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: dollars})
				}
				return out
			}},
	}
}

func (*measures) Happenings() []monitoring.Happening {
	labels := []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "status", Values: states}}
	return []monitoring.Happening{
		{Name: ended, About: "A batch row finished", Severity: monitoring.Info, Labels: labels, Values: []string{"duration", "tokens"}},
		{Name: failed, About: "A batch row failed", Severity: monitoring.Warning, Labels: labels, Values: []string{"duration", "tokens"}},
	}
}
