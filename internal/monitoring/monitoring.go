// Package monitoring collects bounded, redacted metrics and events from registered features for OpenTelemetry export and Prometheus scraping.
package monitoring

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	monitoringconfig "github.com/lotekrelay/icebath/v2/internal/monitoring/config"
)

// Kind identifies how a metric aggregates values.
type Kind int

const (
	// Instantaneous value such as active jobs or memory usage.
	Gauge Kind = iota
	// Monotonic total since process start.
	Counter
	// Distribution of observed values across buckets.
	Histogram
)

// String returns the Prometheus type name for the metric kind.
func (k Kind) String() string {
	switch k {
	case Counter:
		return "counter"
	case Histogram:
		return "histogram"
	}
	return "gauge"
}

// Metric defines a monitored measurement, either polled via Read or derived from events.
type Metric struct {
	// Globally unique dot-separated name prefixed with "icebath.", such as "icebath.service.up".
	Name string
	// Human-readable description exported to Prometheus and OTLP.
	About string
	// OpenTelemetry unit string (e.g., "1", "s", "By", or "{run}").
	Unit   string
	Kind   Kind
	Labels []Label
	// Read polls current points; nil when derived from From event name (using Value for histograms).
	Read  func(ctx context.Context) []Point
	From  string
	Value string
	// Ascending histogram bucket upper bounds; defaults to seconds from 0.1s to 3600s when nil.
	Bounds []float64
}

// Label defines a metric or event label. Values are bounded to allowed enums or sanitized identifiers; Opaque labels hash user-defined values before export.
type Label struct {
	Name   string
	Values []string
	Opaque bool
}

// CauseLabel is the standard label name for an event's Cause.
const CauseLabel = "cause"

// Point is a single metric sample with label key-value pairs.
type Point struct {
	Labels map[string]string
	Value  float64
}

// Severity indicates the importance of an event.
type Severity int

const (
	Info Severity = iota
	Warning
	Error
)

// String returns the lowercase severity name.
func (s Severity) String() string {
	switch s {
	case Warning:
		return "warning"
	case Error:
		return "error"
	}
	return "info"
}

// Happening declares an event type that a feature can emit.
type Happening struct {
	// Globally unique event name, such as "icebath.service.died".
	Name  string
	About string
	// Severity level for events of this type.
	Severity Severity
	Labels   []Label
	// Numeric field names attached to events, such as "duration" in seconds.
	Values []string
}

// Event is a feature occurrence filtered against its declared Happening before recording.
type Event struct {
	// Registered Happening name; undeclared events are dropped.
	Name  string
	Cause Cause
	// Label values keyed by label name.
	Labels map[string]string
	// Numeric values keyed by field name.
	Values map[string]float64
	// Event timestamp; defaults to time.Now() when zero.
	At time.Time
}

type Registrant interface {
	// Metrics returns metric definitions; avoid blocking I/O outside Read callbacks.
	Metrics() []Metric
}

// Teller is a Registrant that declares event types emitted via Tell.
type Teller interface {
	// Happenings returns the event types emitted by this registrant.
	Happenings() []Happening
}

// Watcher is a Registrant that runs a background loop to emit state-change events.
type Watcher interface {
	// Watch emits state-change events through tell until ctx is canceled.
	Watch(ctx context.Context, tell func(Event))
}

type Registry struct {
	registrants []Registrant
	// Parent Monitoring host when nested, or nil on the root host.
	host *Monitoring
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host returns the parent Monitoring instance for a nested registry.
func (r *Registry) Host() *Monitoring {
	return r.host
}

// Metrics returns all metrics across registrants in registration order.
func (r *Registry) Metrics() []Metric {
	var metrics []Metric
	for _, registrant := range r.registrants {
		metrics = append(metrics, registrant.Metrics()...)
	}
	return metrics
}

// Happenings returns all declared event types in registration order.
func (r *Registry) Happenings() []Happening {
	var out []Happening
	for _, registrant := range r.all() {
		if teller, ok := registrant.(Teller); ok {
			out = append(out, teller.Happenings()...)
		}
	}
	return out
}

// watchers returns all Watcher registrants in registration order.
func (r *Registry) watchers() []Watcher {
	var out []Watcher
	for _, registrant := range r.all() {
		if watcher, ok := registrant.(Watcher); ok {
			out = append(out, watcher)
		}
	}
	return out
}

// all flattens nested registries into a single slice of registrants.
func (r *Registry) all() []Registrant {
	var out []Registrant
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			out = append(out, nested.all()...)
			continue
		}
		out = append(out, registrant)
	}
	return out
}

// plainWord validates unenumerated non-opaque label values.
var plainWord = lazyRegexp(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Other replaces disallowed or invalid label values.
const Other = "other"

// Monitoring coordinates metric collection, event recording, Prometheus scraping, and OpenTelemetry export.
type Monitoring struct {
	Registry
	config *config.Config
	// Process start timestamp used as the counter baseline.
	started time.Time
	// Path to the local HMAC key file for opaque IDs.
	keyPath string
	// Process role (server, or embedded for a program that runs an icebath server in its own process) exported as a resource attribute.
	purpose atomic.Value
	// Lock-free lookup tables for declared events and derived metrics; nil until startup.
	tables atomic.Pointer[tables]

	mu sync.Mutex
	// Derived counter and histogram tallies keyed by metric name and label set.
	tallies map[string]*tally
	// Events buffered before the monitoring service starts.
	early []Event
	// Recent event ring (oldest first) and pending export queue.
	recent []Told
	queue  []Told
	// Total queued events dropped due to queue overflow since startup.
	dropped int64
	// Per-signal delivery status.
	signals map[string]*Send
	// Local HMAC key state for opaque IDs.
	key       []byte
	keyIssue  string
	keyLoaded bool
	// Serializes /metrics token generation outside m.mu because saving may log.
	minting sync.Mutex
	// Caches label redaction results separately from m.mu.
	cleaning sync.Mutex
	cleaned  map[string]bool
	// Notifies the export loop when new events are queued.
	wake chan struct{}
	// Atomic export flags and queue cap updated by the service loop.
	taking     atomic.Bool
	diagnosing atomic.Bool
	most       atomic.Int64
}

// tables indexes declared events and derived metrics for a given registrant count.
type tables struct {
	count   int
	known   map[string]Happening
	derived map[string][]Metric
}

func New(cfg *config.Config) *Monitoring {
	monitoringconfig.Register(cfg, labelOptions)
	m := &Monitoring{config: cfg, started: time.Now(), keyPath: filepath.Join(cfg.Dir(), "monitoring", "key"), tallies: map[string]*tally{},
		signals: map[string]*Send{}, cleaned: map[string]bool{}, wake: make(chan struct{}, 1)}
	m.Registry.host = m
	m.purpose.Store(install.Embedded)
	m.most.Store(monitoringconfig.QueueDefault)
	return m
}

// Register adds a registrant and binds nested registries to this Monitoring host.
func (m *Monitoring) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = m
	}
	m.Registry.Register(registrant)
}

// As sets the process role (server or embedded) reported in telemetry. Until it runs the role is embedded, so only a process that says
// it is the icebath server is reported as one.
func (m *Monitoring) As(purpose install.Purpose) {
	m.purpose.Store(purpose)
}

// Purpose returns the configured process role.
func (m *Monitoring) Purpose() install.Purpose {
	purpose, _ := m.purpose.Load().(install.Purpose)
	return purpose
}

// declare rebuilds event and derived metric tables when the registrant count changes, without holding m.mu.
func (m *Monitoring) declare() *tables {
	count := len(m.all())
	if read := m.tables.Load(); read != nil && read.count == count {
		return read
	}
	read := &tables{count: count, known: map[string]Happening{}, derived: map[string][]Metric{}}
	for _, happening := range append(ownHappenings(), m.Happenings()...) {
		if _, taken := read.known[happening.Name]; !taken && happening.Name != "" {
			read.known[happening.Name] = happening
		}
	}
	for _, metric := range m.metrics() {
		if metric.From != "" && metric.Read == nil && (metric.Kind == Counter || metric.Kind == Histogram) {
			read.derived[metric.From] = append(read.derived[metric.From], metric)
		}
	}
	m.tables.Store(read)
	return read
}

// metrics returns deduplicated metrics with host metrics taking precedence.
func (m *Monitoring) metrics() []Metric {
	var out []Metric
	for _, metric := range append(own{monitoring: m}.Metrics(), m.Registry.Metrics()...) {
		if metric.Name == "" || slices.ContainsFunc(out, func(taken Metric) bool { return taken.Name == metric.Name }) {
			continue
		}
		out = append(out, metric)
	}
	return out
}

// bound returns a sanitized label value or Other if disallowed, preserving empty strings.
func (m *Monitoring) bound(l Label, value string) string {
	switch {
	case value == "":
		return ""
	case l.Opaque:
		// Metric backends cap label length (Cortex and Mimir default max_label_value_length to 2048 bytes);
		// truncate opaque values to 256 UTF-8-safe bytes.
		if len(value) > 256 {
			return strings.ToValidUTF8(value[:256], "")
		}
		return value
	case l.Values != nil:
		if slices.Contains(l.Values, value) {
			return value
		}
		return Other
	case plainWord().MatchString(value) && m.clean(value):
		return value
	}
	return Other
}

// bounded filters and orders label values according to declared labels.
func (m *Monitoring) bounded(declared []Label, given map[string]string) []Pair {
	var out []Pair
	for _, label := range declared {
		if value := m.bound(label, given[label.Name]); value != "" {
			out = append(out, Pair{Name: label.Name, Value: value, Opaque: label.Opaque})
		}
	}
	return out
}

// Pair is a validated label name-value pair, indicating whether Value must be hashed on export.
type Pair struct {
	Name   string
	Value  string
	Opaque bool
}

// Config returns the host configuration.
func (m *Monitoring) Config() *config.Config {
	return m.config
}

// Started returns the process start time.
func (m *Monitoring) Started() time.Time {
	return m.started
}

// nudge wakes the export loop without blocking.
func (m *Monitoring) nudge() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}
