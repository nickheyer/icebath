package monitoring

import (
	"context"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/trajectories"
)

// Event names for saved trajectories and finished compression jobs.
const (
	saved      = "icebath.trajectories.saved"
	compressed = "icebath.trajectories.compression"
)

// Label values for saved trajectory outcomes and compression job states.
var (
	outcomes = []string{"completed", "failed"}
	states   = []string{trajectories.Done, trajectories.Stopped, trajectories.Failed}
)

type measures struct {
	trajectories *trajectories.Trajectories
	mu           sync.Mutex
	// Cumulative bytes written and tokens saved per profile.
	written, spared map[string]float64
}

// Register adds trajectory metrics and events to the monitoring host.
func Register(host *monitoring.Monitoring, tj *trajectories.Trajectories) {
	m := &measures{trajectories: tj, written: map[string]float64{}, spared: map[string]float64{}}
	host.Register(m)
	tj.Telling(func(told trajectories.Told) {
		m.mu.Lock()
		m.written[told.Profile] += float64(told.Bytes)
		m.mu.Unlock()
		outcome := "failed"
		if told.Completed {
			outcome = "completed"
		}
		host.Tell(monitoring.Event{Name: saved, Labels: map[string]string{"profile": told.Profile, "outcome": outcome},
			Values: map[string]float64{"bytes": float64(told.Bytes)}})
	}, func(ended trajectories.Ended) {
		m.mu.Lock()
		m.spared[ended.Profile] += float64(ended.Saved)
		m.mu.Unlock()
		host.Tell(monitoring.Event{Name: compressed, Labels: map[string]string{"profile": ended.Profile, "state": ended.State},
			Values: map[string]float64{"trajectories": float64(ended.Total), "compressed": float64(ended.Compressed),
				"tokens_saved": float64(ended.Saved), "seconds": ended.Seconds}})
	})
}

// points converts per-profile counters into monitoring points.
func (m *measures) points(sums map[string]float64) []monitoring.Point {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]monitoring.Point, 0, len(sums))
	for name, sum := range sums {
		out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: sum})
	}
	return out
}

func (m *measures) Metrics() []monitoring.Metric {
	profileLabel := monitoring.Label{Name: "profile", Opaque: true}
	return []monitoring.Metric{
		{Name: "icebath.trajectories.saved", About: "Sessions saved as trajectories", Unit: "{trajectory}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{profileLabel, {Name: "outcome", Values: outcomes}}, From: saved},
		{Name: "icebath.trajectories.written", About: "Bytes written for saved trajectories", Unit: "By", Kind: monitoring.Counter,
			Labels: []monitoring.Label{profileLabel}, Read: func(context.Context) []monitoring.Point { return m.points(m.written) }},
		{Name: "icebath.trajectories.size", About: "Trajectory file size per profile", Unit: "By", Kind: monitoring.Gauge,
			Labels: []monitoring.Label{profileLabel}, Read: func(context.Context) []monitoring.Point {
				cfg := m.trajectories.Settings()
				names, err := profile.Names(cfg)
				if err != nil {
					return nil
				}
				out := make([]monitoring.Point, 0, len(names))
				for _, name := range names {
					out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: float64(m.trajectories.Size(cfg.In(name)))})
				}
				return out
			}},
		{Name: "icebath.trajectories.compressions", About: "Active trajectory compressions in this process", Unit: "{compression}",
			Kind: monitoring.Gauge, Read: func(context.Context) []monitoring.Point {
				return []monitoring.Point{{Value: float64(m.trajectories.Going())}}
			}},
		{Name: "icebath.trajectories.compressions.ended", About: "Finished trajectory compressions by state", Unit: "{compression}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{profileLabel, {Name: "state", Values: states}}, From: compressed},
		{Name: "icebath.trajectories.compressions.duration", About: "Trajectory compression duration", Unit: "s",
			Kind: monitoring.Histogram, Labels: []monitoring.Label{{Name: "state", Values: states}}, From: compressed, Value: "seconds",
			Bounds: []float64{1, 10, 60, 300, 900, 1800, 3600, 7200, 14400, 43200}},
		{Name: "icebath.trajectories.tokens.saved", About: "Tokens saved by trajectory compressions", Unit: "{token}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{profileLabel}, Read: func(context.Context) []monitoring.Point {
				return m.points(m.spared)
			}},
	}
}

func (*measures) Happenings() []monitoring.Happening {
	profileLabel := monitoring.Label{Name: "profile", Opaque: true}
	return []monitoring.Happening{
		{Name: saved, About: "A session was saved as a trajectory", Severity: monitoring.Info,
			Labels: []monitoring.Label{profileLabel, {Name: "outcome", Values: outcomes}}, Values: []string{"bytes"}},
		{Name: compressed, About: "A trajectory compression finished", Severity: monitoring.Info,
			Labels: []monitoring.Label{profileLabel, {Name: "state", Values: states}},
			Values: []string{"trajectories", "compressed", "tokens_saved", "seconds"}},
	}
}
