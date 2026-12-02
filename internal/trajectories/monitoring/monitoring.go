package monitoring

import (
	"context"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
)

// Names of the events of a session saved as a trajectory and of a compression that ended
const (
	saved      = "icebath.trajectories.saved"
	compressed = "icebath.trajectories.compression"
)

// How the reply of a session saved ended, and how a compression did
var (
	outcomes = []string{"completed", "failed"}
	states   = []string{trajectories.Done, trajectories.Stopped, trajectories.Failed}
)

type measures struct {
	trajectories *trajectories.Trajectories
	mu           sync.Mutex
	// Bytes of the sessions saved here and tokens the compressions that ended here saved, by profile
	written, spared map[string]float64
}

// What the trajectories measure of themselves: the sessions saved by how their reply ended, the bytes they and every file of trajectories
// take, the compressions going on and those that ended with the tokens they saved; each session saved and each compression that ended told
// as an event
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

// Points of a sum kept by profile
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
		{Name: "icebath.trajectories.saved", About: "Sessions saved as trajectories as their replies ended", Unit: "{trajectory}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{profileLabel, {Name: "outcome", Values: outcomes}}, From: saved},
		{Name: "icebath.trajectories.written", About: "Bytes of the sessions saved as trajectories", Unit: "By", Kind: monitoring.Counter,
			Labels: []monitoring.Label{profileLabel}, Read: func(context.Context) []monitoring.Point { return m.points(m.written) }},
		{Name: "icebath.trajectories.size", About: "Bytes the files of trajectories of each profile take", Unit: "By", Kind: monitoring.Gauge,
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
		{Name: "icebath.trajectories.compressions", About: "Compressions of trajectories going on here", Unit: "{compression}",
			Kind: monitoring.Gauge, Read: func(context.Context) []monitoring.Point {
				return []monitoring.Point{{Value: float64(m.trajectories.Going())}}
			}},
		{Name: "icebath.trajectories.compressions.ended", About: "Compressions of trajectories that ended, by how", Unit: "{compression}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{profileLabel, {Name: "state", Values: states}}, From: compressed},
		{Name: "icebath.trajectories.compressions.duration", About: "How long each compression of trajectories ran", Unit: "s",
			Kind: monitoring.Histogram, Labels: []monitoring.Label{{Name: "state", Values: states}}, From: compressed, Value: "seconds",
			Bounds: []float64{1, 10, 60, 300, 900, 1800, 3600, 7200, 14400, 43200}},
		{Name: "icebath.trajectories.tokens.saved", About: "Tokens the compressions of trajectories saved", Unit: "{token}",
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
		{Name: compressed, About: "A compression of trajectories ended", Severity: monitoring.Info,
			Labels: []monitoring.Label{profileLabel, {Name: "state", Values: states}},
			Values: []string{"trajectories", "compressed", "tokens_saved", "seconds"}},
	}
}
