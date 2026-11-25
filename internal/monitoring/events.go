package monitoring

import (
	"math"
	"slices"
	"strings"
	"time"
)

// An event as it is kept: what its kind allows of what was told, nothing more
type Told struct {
	Name     string
	Severity Severity
	Cause    Cause
	Labels   []Pair
	Values   []Number
	At       time.Time
}

// One number an event carries
type Number struct {
	Name  string
	Value float64
}

// Events kept for the screen, the newest last
const recentKept = 200

// Events told before the monitoring service started, kept until it starts and then taken in order
const earlyKept = 256

// Upper bounds of the buckets of a histogram that names none: seconds from a tenth to an hour
var defaultBounds = []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1800, 3600}

// Keeps the event, bounded by the kind it names, among those told lately, in the counts of the measures counted from it and, while the
// export takes events, among those waiting to be sent. Never blocks and never fails the teller: an event of no kind declared is dropped.
// Before the monitoring service starts, while features still register, the event waits and is taken as the service starts
func (m *Monitoring) Tell(event Event) {
	defer func() { recover() }()
	if event.At.IsZero() {
		event.At = time.Now()
	}
	read := m.tables.Load()
	m.mu.Lock()
	defer m.mu.Unlock()
	if read == nil {
		if len(m.early) < earlyKept {
			m.early = append(m.early, event)
		}
		return
	}
	m.keep(read, event)
}

// Keeps one event as Tell does, by the kinds declared, the lock held
func (m *Monitoring) keep(read *tables, event Event) {
	happening, ok := read.known[event.Name]
	if !ok {
		return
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
	if diagnostic(told.Name) && m.diagnosing.Load() || !diagnostic(told.Name) && m.taking.Load() {
		m.queue = append(m.queue, told)
		if over := len(m.queue) - int(m.most.Load()); over > 0 {
			m.queue = slices.Clone(m.queue[over:])
			m.dropped += int64(over)
		}
		m.nudge()
	}
}

// Reads what the features declare and takes the events told before the monitoring service started, as it starts: the features have
// registered by then
func (m *Monitoring) opening() {
	read := m.declare()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, event := range m.early {
		m.keep(read, event)
	}
	m.early = nil
}

// The cause as an event keeps it: one of the causes, unknown for a word that is none, empty for none
func caused(cause Cause) Cause {
	if cause == "" || slices.Contains(Causes, string(cause)) {
		return cause
	}
	return Unknown
}

// The events told lately, the newest last
func (m *Monitoring) Recent() []Told {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.recent)
}

// Events waiting to be sent now, and those dropped since the process started as the queue was full
func (m *Monitoring) Queued() (int, int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.queue), m.dropped
}

// Takes up to n events waiting to be sent, the oldest first
func (m *Monitoring) take(n int) []Told {
	m.mu.Lock()
	defer m.mu.Unlock()
	n = min(n, len(m.queue))
	batch := slices.Clone(m.queue[:n])
	m.queue = slices.Clone(m.queue[n:])
	return batch
}

// Has the events of the features and the warnings and errors of the log told from now on wait to be sent, each as it says, up to most of
// them; what waits that is no longer to be sent is dropped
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

// The count or the buckets of one measure counted from events, for one set of labels
type tally struct {
	metric Metric
	labels []Pair
	// Events counted, or values taken
	count float64
	// Of a histogram: how many values fell in each bucket, the last past every bound, their sum and the least and most of them
	buckets  []uint64
	sum      float64
	low, top float64
}

// Counts the event in every measure counted from its kind, the lock held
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

// Takes one value into the buckets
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

// Bounds of a histogram, the default ones for none
func boundsOf(bounds []float64) []float64 {
	if len(bounds) == 0 {
		return defaultBounds
	}
	return bounds
}

// Labels as one text, which tells one set from another
func joined(labels []Pair) string {
	parts := make([]string, len(labels))
	for i, label := range labels {
		parts[i] = label.Name + "=" + label.Value
	}
	return strings.Join(parts, "\x00")
}
