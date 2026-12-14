package monitoring

import (
	"math"
	"slices"
	"strings"
	"time"
)

// Told is a validated event trimmed to the labels and values declared by its Happening.
type Told struct {
	Name     string
	Severity Severity
	Cause    Cause
	Labels   []Pair
	Values   []Number
	At       time.Time
}

// Number is a named numeric measurement attached to an event.
type Number struct {
	Name  string
	Value float64
}

// recentKept is the maximum number of recent events retained in memory, oldest first.
const recentKept = 200

// earlyKept buffers events recorded before the monitoring service starts.
const earlyKept = 256

// defaultBounds defines default histogram bucket upper bounds in seconds.
var defaultBounds = []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1800, 3600}

// Tell records an event against declared happenings, derived metrics, and the export queue.
// It never blocks or panics, drops undeclared events, and buffers early events until startup.
func (m *Monitoring) Tell(event Event) {
	m.record(event, true)
}

// record stores an event against declared happenings and derived metrics, optionally queuing it for background export.
func (m *Monitoring) record(event Event, enqueue bool) (told Told) {
	defer func() { recover() }()
	if event.At.IsZero() {
		event.At = time.Now()
	}
	read := m.tables.Load()
	m.mu.Lock()
	defer m.mu.Unlock()
	if read == nil {
		if enqueue && len(m.early) < earlyKept {
			m.early = append(m.early, event)
		}
		return Told{Name: event.Name, Severity: Info, Cause: caused(event.Cause), At: event.At}
	}
	return m.keep(read, event, enqueue)
}

// keep stores one validated event while m.mu is held.
func (m *Monitoring) keep(read *tables, event Event, enqueue bool) Told {
	happening, ok := read.known[event.Name]
	if !ok {
		return Told{Name: event.Name, Severity: Info, Cause: caused(event.Cause), At: event.At}
	}
	told := Told{Name: happening.Name, Severity: happening.Severity, Cause: caused(event.Cause), Labels: m.bounded(happening.Labels,
		event.Labels), At: event.At}
	for _, name := range happening.Values {
		if value, ok := event.Values[name]; ok && !math.IsNaN(value) && !math.IsInf(value, 0) {
			told.Values = append(told.Values, Number{Name: name, Value: value})
		}
	}
	m.recent = append(m.recent, told)
	if over := len(m.recent) - recentKept; over > 0 {
		m.recent = slices.Clone(m.recent[over:])
	}
	m.count(read, told)
	if enqueue && (diagnostic(told.Name) && m.diagnosing.Load() || !diagnostic(told.Name) && m.taking.Load()) {
		m.queue = append(m.queue, told)
		if over := len(m.queue) - int(m.most.Load()); over > 0 {
			m.queue = slices.Clone(m.queue[over:])
			m.dropped += int64(over)
		}
		m.nudge()
	}
	return told
}

// opening loads declared event tables and flushes events buffered before startup.
func (m *Monitoring) opening() {
	read := m.declare()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, event := range m.early {
		m.keep(read, event, true)
	}
	m.early = nil
}

// caused normalizes cause to a known Cause, Unknown, or empty.
func caused(cause Cause) Cause {
	if cause == "" || slices.Contains(Causes, string(cause)) {
		return cause
	}
	return Unknown
}

// Recent returns a copy of recently recorded events, oldest first.
func (m *Monitoring) Recent() []Told {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.recent)
}

// Queued returns the current export queue length and total dropped event count.
func (m *Monitoring) Queued() (int, int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.queue), m.dropped
}

// take pops up to n queued events, oldest first.
func (m *Monitoring) take(n int) []Told {
	m.mu.Lock()
	defer m.mu.Unlock()
	n = min(n, len(m.queue))
	batch := slices.Clone(m.queue[:n])
	m.queue = slices.Clone(m.queue[n:])
	return batch
}

// taken configures export queuing for feature events and diagnostic logs up to most items.
func (m *Monitoring) taken(events, logs bool, most int) {
	m.most.Store(int64(max(most, 1)))
	was, wasLogs := m.taking.Swap(events), m.diagnosing.Swap(logs)
	if was == events && wasLogs == logs {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.queue = slices.DeleteFunc(m.queue, func(told Told) bool { return diagnostic(told.Name) && !logs || !diagnostic(told.Name) && !events })
}

// tally aggregates event counts or histogram buckets for one metric and label set.
type tally struct {
	metric Metric
	labels []Pair
	// Total events counted or values observed.
	count float64
	// Histogram bucket counts (including +Inf overflow), sum, min, and max.
	buckets  []uint64
	sum      float64
	low, top float64
}

// count updates derived metrics matching told while m.mu is held.
func (m *Monitoring) count(read *tables, told Told) {
	for _, metric := range read.derived[told.Name] {
		var labels []Pair
		for _, label := range metric.Labels {
			value := ""
			if label.Name == CauseLabel {
				value = string(told.Cause)
			} else if i := slices.IndexFunc(told.Labels, func(p Pair) bool { return p.Name == label.Name }); i >= 0 {
				value = told.Labels[i].Value
			}
			if value = m.bound(label, value); value != "" {
				labels = append(labels, Pair{Name: label.Name, Value: value, Opaque: label.Opaque})
			}
		}
		key := metric.Name + "\x00" + joined(labels)
		t, ok := m.tallies[key]
		if !ok {
			t = &tally{metric: metric, labels: labels}
			m.tallies[key] = t
		}
		if metric.Kind == Counter {
			t.count++
			continue
		}
		i := slices.IndexFunc(told.Values, func(n Number) bool { return n.Name == metric.Value })
		if i < 0 {
			continue
		}
		t.observe(told.Values[i].Value, boundsOf(metric.Bounds))
	}
}

// observe records a numeric value into histogram buckets.
func (t *tally) observe(value float64, bounds []float64) {
	if t.buckets == nil {
		t.buckets = make([]uint64, len(bounds)+1)
		t.low, t.top = value, value
	}
	at, _ := slices.BinarySearch(bounds, value)
	t.buckets[at]++
	t.count++
	t.sum += value
	t.low, t.top = min(t.low, value), max(t.top, value)
}

// boundsOf returns bounds or defaultBounds if empty.
func boundsOf(bounds []float64) []float64 {
	if len(bounds) == 0 {
		return defaultBounds
	}
	return bounds
}

// joined formats label pairs into a canonical lookup key.
func joined(labels []Pair) string {
	parts := make([]string, len(labels))
	for i, label := range labels {
		parts[i] = label.Name + "=" + label.Value
	}
	return strings.Join(parts, "\x00")
}
