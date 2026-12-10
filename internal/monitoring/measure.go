package monitoring

import (
	"context"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// Measure pairs a Metric definition with its sampled or tallied data points.
type Measure struct {
	Metric
	Points []Sample
}

// Sample is one collected data point or histogram distribution.
type Sample struct {
	Labels []Pair
	Value  float64
	// Histogram bucket counts (including +Inf overflow), bounds, sum, min, and max.
	Buckets  []uint64
	Bounds   []float64
	Sum      float64
	Low, Top float64
}

// pointsKept caps the data points collected per metric to limit cardinality.
const pointsKept = 2000

// measureTime limits how long a collection waits for metric readers.
const measureTime = 10 * time.Second

type sharedKey struct{}

// shared caches per-collection reads keyed by name.
type shared struct {
	mu     sync.Mutex
	values map[string]*sharedValue
}

type sharedValue struct {
	once  sync.Once
	value any
}

// Shared deduplicates expensive reads within a single metric collection using key.
func Shared[T any](ctx context.Context, key string, read func() T) T {
	memo, ok := ctx.Value(sharedKey{}).(*shared)
	if !ok {
		return read()
	}
	memo.mu.Lock()
	value, ok := memo.values[key]
	if !ok {
		value = &sharedValue{}
		memo.values[key] = value
	}
	memo.mu.Unlock()
	value.once.Do(func() { value.value = read() })
	got, _ := value.value.(T)
	return got
}

// Measure collects all registered and derived metrics concurrently within measureTime.
func (m *Monitoring) Measure(ctx context.Context) []Measure {
	if m.tables.Load() != nil {
		m.declare()
	}
	metrics := m.metrics()
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, sharedKey{}, &shared{values: map[string]*sharedValue{}}), measureTime)
	defer cancel()
	var mu sync.Mutex
	read := make([][]Point, len(metrics))
	answered := make([]bool, len(metrics))
	var group sync.WaitGroup
	for i, metric := range metrics {
		if metric.Read == nil {
			continue
		}
		group.Go(func() {
			points := points(ctx, metric)
			mu.Lock()
			defer mu.Unlock()
			if !answered[i] {
				read[i], answered[i] = points, true
			}
		})
	}
	all := make(chan struct{})
	go func() {
		group.Wait()
		close(all)
	}()
	select {
	case <-all:
	case <-ctx.Done():
	}
	mu.Lock()
	var late []string
	for i, metric := range metrics {
		if metric.Read != nil && !answered[i] {
			late = append(late, metric.Name)
		}
		// Ignore late readers after timeout.
		answered[i] = true
	}
	mu.Unlock()
	if len(late) > 0 {
		log.Warn().Strs("measures", late).Msg("Timed out waiting for metrics; omitting late readers")
	}
	out := make([]Measure, 0, len(metrics))
	for i, metric := range metrics {
		measure := Measure{Metric: metric}
		if metric.Read == nil {
			measure.Points = m.tallied(metric)
		} else {
			measure.Points = m.samples(metric, read[i])
		}
		out = append(out, measure)
	}
	return out
}

// points invokes metric.Read and recovers from panics.
func points(ctx context.Context, metric Metric) (out []Point) {
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("measure", metric.Name).Interface("panic", p).Msg("Metric reader panicked")
			out = nil
		}
	}()
	return metric.Read(ctx)
}

// samples filters invalid numbers, bounds labels, deduplicates series, and caps points at pointsKept.
func (m *Monitoring) samples(metric Metric, points []Point) []Sample {
	var out []Sample
	seen := map[string]bool{}
	for _, point := range points {
		if math.IsNaN(point.Value) || math.IsInf(point.Value, 0) {
			continue
		}
		labels := m.bounded(metric.Labels, point.Labels)
		if key := joined(labels); !seen[key] {
			seen[key] = true
			out = append(out, Sample{Labels: labels, Value: point.Value})
		}
		if len(out) >= pointsKept {
			break
		}
	}
	return out
}

// tallied snapshots derived counters and histograms from accumulated event tallies.
func (m *Monitoring) tallied(metric Metric) []Sample {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Sample
	for _, t := range m.tallies {
		if t.metric.Name != metric.Name {
			continue
		}
		sample := Sample{Labels: slices.Clone(t.labels), Value: t.count}
		if metric.Kind == Histogram {
			sample.Buckets, sample.Bounds, sample.Sum, sample.Low, sample.Top = slices.Clone(t.buckets), boundsOf(metric.Bounds), t.sum, t.low, t.top
		}
		out = append(out, sample)
		if len(out) >= pointsKept {
			break
		}
	}
	slices.SortFunc(out, func(a, b Sample) int { return compareLabels(a.Labels, b.Labels) })
	return out
}

// compareLabels orders two label sets canonically.
func compareLabels(a, b []Pair) int {
	switch x, y := joined(a), joined(b); {
	case x < y:
		return -1
	case x > y:
		return 1
	}
	return 0
}
