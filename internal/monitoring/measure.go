package monitoring

import (
	"context"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// One measure as it stands now
type Measure struct {
	Metric
	Points []Sample
}

// One point of a measure as it stands
type Sample struct {
	Labels []Pair
	Value  float64
	// Of a histogram: how many values fell in each bucket, the last past every bound, their sum, and the least and most of them
	Buckets  []uint64
	Bounds   []float64
	Sum      float64
	Low, Top float64
}

// Most points one measure keeps at a collection, those past it left out, so a measure of many labels can't flood the collector
const pointsKept = 2000

// Longest the measures of every registrant may take at a collection. A measure that has not answered by then is left out
const measureTime = 10 * time.Second

type sharedKey struct{}

// What the reads of one collection share, each read once
type shared struct {
	mu     sync.Mutex
	values map[string]*sharedValue
}

type sharedValue struct {
	once  sync.Once
	value any
}

// What read gives, read once for every measure of a collection that asks for the key, so the measures of one feature that come from one
// look at it, such as the services of the runner, cost one look. Read again outside a collection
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

// Every measure of icebath as it stands now: each registrant's read at once within the time a collection has, those counted from events as
// counted, the labels of every point bounded as their measure declares them. A measure that breaks or answers late is left out, said in the
// log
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
		// What answers after this is no part of the collection
		answered[i] = true
	}
	mu.Unlock()
	if len(late) > 0 {
		log.Warn().Strs("measures", late).Msg("Measures did not answer in time and were left out")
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

// Points of a measure as its Read gives them, a panic of it said in the log and none taken
func points(ctx context.Context, metric Metric) (out []Point) {
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("measure", metric.Name).Interface("panic", p).Msg("A measure broke as it was read")
			out = nil
		}
	}()
	return metric.Read(ctx)
}

// Points as a measure keeps them: their labels bounded, each set of labels once, numbers alone, no more than a measure keeps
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

// Points of a measure counted from events, as counted so far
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

// Order of two sets of labels, by their text
func compareLabels(a, b []Pair) int {
	switch x, y := joined(a), joined(b); {
	case x < y:
		return -1
	case x > y:
		return 1
	}
	return 0
}
