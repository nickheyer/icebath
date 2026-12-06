// How icebath stands, read from outside in the tools an operator already has: the measures every feature takes of itself and the events
// it tells of, bounded and free of anything a person or the agent wrote, sent to an OpenTelemetry collector once a user turns the export
// on and served in the Prometheus text format where the server is let. What there is to measure is brought by the features themselves,
// each registering what it measures and tells of
package monitoring

import (
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	monitoringconfig "github.com/nickheyer/icebath/v2/internal/monitoring/config"
)

// How a measure counts
type Kind int

const (
	// A level read as it stands, which goes up and down: a service up, the jobs running, the memory in use
	Gauge Kind = iota
	// A total that only grows while the process runs: the starts of a service, the runs that ended
	Counter
	// How long or how large what happened was, kept in buckets
	Histogram
)

// Word of a kind as Prometheus and the screen name it
func (k Kind) String() string {
	switch k {
	case Counter:
		return "counter"
	case Histogram:
		return "histogram"
	}
	return "gauge"
}

// One measure a feature takes of itself
type Metric struct {
	// Unique across icebath: icebath and the feature first, lower case words joined by dots, such as icebath.service.up
	Name string
	// What it measures, a phrase a user reads, as the scrape and the collector describe it
	About string
	// Unit as OpenTelemetry names it: 1 for a flag or a count, s, By, or a word in braces such as {run}
	Unit   string
	Kind   Kind
	Labels []Label
	// Its points as they stand now, read when the measures are taken. Nil for a measure counted from events: From names the kind of
	// event, a Counter then counts its events by the labels the measure names, a Histogram takes the value of each named Value
	Read  func(ctx context.Context) []Point
	From  string
	Value string
	// Upper bounds of the buckets of a histogram, lowest first. Seconds from a tenth to an hour when nil
	Bounds []float64
}

// A label of a measure or an event. Its values are words of the code, never what a user wrote: a value outside Values is kept as other;
// with Values nil a value must be lower case letters, digits, dots, dashes and underscores, at most 64, or it is kept as other. The value of
// an Opaque label names something of a person, such as a profile, a job or a board: shown as it is on this computer and sent elsewhere as
// an id made from it with a key that never leaves this computer
type Label struct {
	Name   string
	Values []string
	Opaque bool
}

// The label every event carries, which a measure counted from events may name: the cause the event gives, one of Causes
const CauseLabel = "cause"

// One value of a measure, with the value of each of its labels by name
type Point struct {
	Labels map[string]string
	Value  float64
}

// How serious an event is
type Severity int

const (
	Info Severity = iota
	Warning
	Error
)

// Word of a severity as the export names it
func (s Severity) String() string {
	switch s {
	case Warning:
		return "warning"
	case Error:
		return "error"
	}
	return "info"
}

// A kind of event a feature tells of
type Happening struct {
	// Unique across icebath, as the name of a measure: icebath.service.died
	Name  string
	About string
	// How serious each event of it is
	Severity Severity
	Labels   []Label
	// Names of the numbers each event carries, such as duration, in the unit the name says or seconds for a length of time
	Values []string
}

// Something that happened, as a feature tells it. What it says is bounded by the Happening it names before it is kept: labels it does not
// declare and numbers it does not name are dropped, values are kept as its labels allow
type Event struct {
	// Name of a Happening a registrant declared. An event of no declared kind is dropped
	Name  string
	Cause Cause
	// Value of each label by name
	Labels map[string]string
	// Each number by name
	Values map[string]float64
	// When it happened, now when zero
	At time.Time
}

type Registrant interface {
	// Measures the feature takes of itself, read at every collection without waiting on anything: what is slow goes in their Read
	Metrics() []Metric
}

// Registrant that tells of what happens to its feature, each event handed to the host's Tell as it happens
type Teller interface {
	// Kinds of event it tells of
	Happenings() []Happening
}

// Registrant that looks every while at how its feature stands and tells what changed since it last looked, such as the services that died
// or a chat app that lost its connection
type Watcher interface {
	// Tells each change through tell until the context ends. Runs in the monitoring service while icebath runs
	Watch(ctx context.Context, tell func(Event))
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Monitoring
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host the registry is nested in, through which plugins tell of events and read how the export stands
func (r *Registry) Host() *Monitoring {
	return r.host
}

// Every measure the registrants take, in the order they were registered
func (r *Registry) Metrics() []Metric {
	var metrics []Metric
	for _, registrant := range r.registrants {
		metrics = append(metrics, registrant.Metrics()...)
	}
	return metrics
}

// Every kind of event the registrants tell of, in the order they were registered
func (r *Registry) Happenings() []Happening {
	var out []Happening
	for _, registrant := range r.all() {
		if teller, ok := registrant.(Teller); ok {
			out = append(out, teller.Happenings()...)
		}
	}
	return out
}

// Every registrant that looks at how its feature stands every while, in the order they were registered
func (r *Registry) watchers() []Watcher {
	var out []Watcher
	for _, registrant := range r.all() {
		if watcher, ok := registrant.(Watcher); ok {
			out = append(out, watcher)
		}
	}
	return out
}

// Every registrant, those of nested registries in their place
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

// Words a label value of the code is made of when its label names no values
var word = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Value a label keeps for a value it does not allow
const Other = "other"

// The measures and events of icebath: what every feature measures of itself and tells of, kept in this process, the counts and buckets of
// the measures counted from events, the events lately told, and the export of them to a collector that the monitoring service runs
type Monitoring struct {
	Registry
	config *config.Config
	// When this process started, which counters count from
	started time.Time
	// File of the key the ids of what a user named are made with
	keyPath string
	// What this process is as the export names it, the server or a window
	purpose atomic.Value
	// Kinds of event and the measures counted from events as the registrants declare them, read as the service starts and again whenever
	// registrants were added. nil before, while features still register. Read without the lock, so telling an event runs no code of a
	// registrant
	tables atomic.Pointer[tables]

	mu sync.Mutex
	// Counts and buckets of the measures counted from events, by measure and labels
	tallies map[string]*tally
	// Events told before the monitoring service started, as features still registered, taken as it starts
	early []Event
	// Events told lately, the newest last, and those waiting to be sent while the export takes them
	recent []Told
	queue  []Told
	// Events that waited to be sent and were dropped as the queue was full, since the process started
	dropped int64
	// How each signal went to the collector
	signals map[string]*Send
	// The key ids are made with, read or made once the service starts
	key       []byte
	keyIssue  string
	keyLoaded bool
	// One token of /metrics is made at a time, apart from the lock, as keeping it may write to the log
	minting sync.Mutex
	// What the redaction said of each word a label carried, apart from the lock, as labels are bounded while it is held
	cleaning sync.Mutex
	cleaned  map[string]bool
	// Wakes the export when events wait
	wake chan struct{}
	// The export takes the events of the features, takes the warnings and errors of the log, and the most that wait. Set by the service
	// from the settings, read where events are told without touching the settings
	taking     atomic.Bool
	diagnosing atomic.Bool
	most       atomic.Int64
}

// The kinds of event and the measures counted from events, by name, as the registrants declared them when there were so many of them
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
	m.purpose.Store(install.Window)
	m.most.Store(monitoringconfig.QueueDefault)
	return m
}

// Adds a registrant. A registry nested in the host reaches it through Host
func (m *Monitoring) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = m
	}
	m.Registry.Register(registrant)
}

// Says what this process is, the server or a window, which the export names it by
func (m *Monitoring) As(purpose install.Purpose) {
	m.purpose.Store(purpose)
}

// What this process is, the server or a window
func (m *Monitoring) Purpose() install.Purpose {
	purpose, _ := m.purpose.Load().(install.Purpose)
	return purpose
}

// The kinds of event and the measures counted from them as the registrants declare them, read again whenever registrants were added since
// the last reading. Never called holding the lock, as it runs the code of the registrants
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

// Every measure of icebath: the host's own first, then each registrant's, the first of a name taken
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

// bound returns the value the label keeps: the value itself when the label allows it, otherwise other. An empty value stays empty.
func (m *Monitoring) bound(l Label, value string) string {
	switch {
	case value == "":
		return ""
	case l.Opaque:
		// Metric backends cap a label value's length (Cortex and Mimir default max_label_value_length to 2048 bytes), so an opaque value
		// keeps at most 256 bytes, never cutting a character in two.
		if len(value) > 256 {
			return strings.ToValidUTF8(value[:256], "")
		}
		return value
	case l.Values != nil:
		if slices.Contains(l.Values, value) {
			return value
		}
		return Other
	case word.MatchString(value) && m.clean(value):
		return value
	}
	return Other
}

// The labels of a point or an event as the declared labels keep them, in their order, the undeclared and empty left out
func (m *Monitoring) bounded(declared []Label, given map[string]string) []Pair {
	var out []Pair
	for _, label := range declared {
		if value := m.bound(label, given[label.Name]); value != "" {
			out = append(out, Pair{Name: label.Name, Value: value, Opaque: label.Opaque})
		}
	}
	return out
}

// One label as it is kept: its name, its value, and whether the value leaves this computer only as an id
type Pair struct {
	Name   string
	Value  string
	Opaque bool
}

// The config the host reads, for its facets
func (m *Monitoring) Config() *config.Config {
	return m.config
}

// When this process started, which the counters count from
func (m *Monitoring) Started() time.Time {
	return m.started
}

// Tells the export events wait, without waiting on it
func (m *Monitoring) nudge() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}
