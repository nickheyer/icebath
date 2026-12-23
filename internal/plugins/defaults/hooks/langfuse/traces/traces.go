package traces

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	langfuseconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// openTurns bounds concurrently open turns. Past it, the least recently updated turn is evicted.
const openTurns = 256

// openOthers bounds concurrently open subagents and helper calls.
const openOthers = 1024

// turnName is the root span name for turn traces.
const turnName = "icebath turn"

// observation stores an in-progress trace span before serialization and export.
type observation struct {
	profile string
	trace   *trace
	id      [8]byte
	// Parent span ID (zero or random sentinel for root spans).
	parent [8]byte
	// Observation display name and Langfuse type (chain, generation, tool, agent, or span).
	name, kind string
	start, end time.Time
	// True for the root observation of a trace.
	root bool
	// Raw input/output payloads and metadata captured from hooks.
	input, output any
	metadata      map[string]any
	// Optional WARNING or ERROR level and status message.
	level, status string
	// Generation-specific model, parameters, token usage, cost, and first-token time.
	model      string
	parameters map[string]any
	usage      map[string]int64
	cost       map[string]float64
	first      time.Time
	ended      bool
}

// trace stores shared metadata and sampling state for all spans in a trace.
type trace struct {
	id   [16]byte
	name string
	// Optional Langfuse session and user identifiers.
	session, user string
	tags          []string
	metadata      map[string]string
	// Whether this trace was selected by the configured sample rate.
	sampled bool
	// Trace-level input and output copied to the root span.
	input, output any
}

// Counts tracks per-profile export metrics since startup.
type Counts struct {
	// Exported, rejected, and dropped observation counts.
	Sent, Refused, Dropped int64
	// Failed export requests and media upload counts.
	Failures             int64
	Uploads, UploadFails int64
	// Timestamps of the last successful export and last attempt.
	Last, Tried time.Time
	// Last export error message and whether project keys were rejected.
	Failure string
	Keys    bool
	// Currently queued, retrying, and disk-spooled counts.
	Waiting, Retrying, Spooled int
}

// Happened describes a notable export event reported to monitoring.
type Happened struct {
	// Event kind: refused, failed, or dropped.
	Kind    string
	Profile string
	// HTTP status code, or 0 for transport errors.
	Status int
	Count  int
}

// Export event kinds.
const (
	HappenedRefused = "refused"
	HappenedFailed  = "failed"
	HappenedDropped = "dropped"
)

// Traces captures active turns, subagents, and helper calls and queues spans for export.
type Traces struct {
	config *config.Config
	runs   *runner.Runner

	mu        sync.Mutex
	turns     map[string]*turn
	subagents map[string]*subagent
	helpers   map[string]*observation
	// Completed observations awaiting batching, keyed by profile.
	waiting map[string][]*observation
	// Batches awaiting delivery or retry, keyed by profile.
	batches map[string][]*batch
	// Total queued and batched observations across all profiles.
	held   int
	counts map[string]*Counts
	// Signals the exporter loop when a batch fills.
	wake chan struct{}
	// Monitoring callback and events buffered while holding the mutex.
	told     func(Happened)
	happened []Happened
	// Functions told when a profile's standing may have moved, with their own lock so they can be told while t.mu is held.
	heard     sync.Mutex
	listeners map[int]func(profile string)
	listened  int
}

func New(cfg *config.Config, runs *runner.Runner) *Traces {
	return &Traces{config: cfg, runs: runs, turns: map[string]*turn{}, subagents: map[string]*subagent{}, helpers: map[string]*observation{},
		waiting: map[string][]*observation{}, batches: map[string][]*batch{}, counts: map[string]*Counts{}, wake: make(chan struct{}, 1),
		listeners: map[int]func(profile string){}}
}

// Listen calls fn with a profile whenever that profile's standing may have moved: a batch was written, sent, refused, dropped, retried or
// spooled to disk, an observation was queued or dropped, a traced turn, subagent or helper call opened or closed, or a test trace was
// sent. When the export service starts or stops fn hears "" for every profile. It returns the function that stops the calls. fn runs on
// the goroutine making the change, possibly while the traces are locked, so it must return at once and must not call into Traces.
func (t *Traces) Listen(fn func(profile string)) (stop func()) {
	t.heard.Lock()
	defer t.heard.Unlock()
	t.listened++
	id := t.listened
	t.listeners[id] = fn
	return func() {
		t.heard.Lock()
		defer t.heard.Unlock()
		delete(t.listeners, id)
	}
}

// moved tells every Listen function that profile's standing may have moved, or every profile's when profile is "".
func (t *Traces) moved(profile string) {
	t.heard.Lock()
	if len(t.listeners) == 0 {
		t.heard.Unlock()
		return
	}
	listeners := make([]func(profile string), 0, len(t.listeners))
	for _, fn := range t.listeners {
		listeners = append(listeners, fn)
	}
	t.heard.Unlock()
	for _, fn := range listeners {
		fn(profile)
	}
}

// Telling registers a callback for monitoring export events.
func (t *Traces) Telling(tell func(Happened)) {
	t.mu.Lock()
	t.told = tell
	t.mu.Unlock()
}

// tell flushes buffered and new events to the monitoring callback outside the lock.
func (t *Traces) tell(happened ...Happened) {
	t.mu.Lock()
	tell, all := t.told, append(t.happened, happened...)
	t.happened = nil
	t.mu.Unlock()
	if tell == nil {
		return
	}
	for _, each := range all {
		tell(each)
	}
}

// countsOf returns or initializes Counts for profile. Caller must hold t.mu.
func (t *Traces) countsOf(profile string) *Counts {
	c := t.counts[profile]
	if c == nil {
		c = &Counts{}
		t.counts[profile] = c
	}
	return c
}

// Counts returns export and queue metrics for profile.
func (t *Traces) Counts(profile string) Counts {
	t.mu.Lock()
	out := *t.countsOf(profile)
	out.Waiting = len(t.waiting[profile])
	for _, b := range t.batches[profile] {
		out.Retrying += len(b.spans)
	}
	t.mu.Unlock()
	out.Spooled = len(spooled(t.config.In(profile)))
	return out
}

// Profiles returns current counts for all profiles that attempted export.
func (t *Traces) Profiles() map[string]Counts {
	t.mu.Lock()
	names := make([]string, 0, len(t.counts))
	for name := range t.counts {
		names = append(names, name)
	}
	t.mu.Unlock()
	out := make(map[string]Counts, len(names))
	for _, name := range names {
		out[name] = t.Counts(name)
	}
	return out
}

// Open returns the count of active turns, subagents, and helper calls of profile, or of every profile when profile is "".
func (t *Traces) Open(profile string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if profile == "" {
		return len(t.turns) + len(t.subagents) + len(t.helpers)
	}
	open := 0
	for _, turn := range t.turns {
		if turn.profile == profile {
			open++
		}
	}
	for _, sub := range t.subagents {
		if sub.obs != nil && sub.obs.profile == profile {
			open++
		}
	}
	for _, o := range t.helpers {
		if o != nil && o.profile == profile {
			open++
		}
	}
	return open
}

// say logs a tracing diagnostic at info when verbose, or debug otherwise.
func say(target Target, profile, message string) {
	if target.Verbose {
		log.Info().Str("profile", profile).Msg("Langfuse: " + message)
		return
	}
	log.Debug().Str("profile", profile).Msg("Langfuse: " + message)
}

// traceID derives a deterministic 16-byte trace ID from seed.
func traceID(seed string) [16]byte {
	sum := sha256.Sum256([]byte(seed))
	var id [16]byte
	copy(id[:], sum[:16])
	return id
}

// spanID generates a random 8-byte span ID.
func spanID() [8]byte {
	var id [8]byte
	rand.Read(id[:])
	return id
}

// sampled applies deterministic trace-ID sampling at the configured rate.
func sampled(id [16]byte, share float64) bool {
	switch {
	case share >= 1:
		return true
	case share <= 0:
		return false
	}
	bound := uint64(share * (1 << 63))
	return binary.BigEndian.Uint64(id[8:16])>>1 < bound
}

// child creates a nested observation under o.
func (o *observation) child(name, kind string, input any, metadata map[string]any) *observation {
	return &observation{profile: o.profile, trace: o.trace, id: spanID(), parent: o.id, name: name, kind: kind, start: time.Now(), input: input,
		metadata: metadata}
}

// close finalizes an observation once and queues it for export. Caller must hold t.mu.
func (t *Traces) close(o *observation) {
	if o == nil || o.ended {
		return
	}
	o.ended = true
	if o.end.IsZero() {
		o.end = time.Now()
	}
	// Closing an observation closes an open turn, subagent or helper call, or queues or drops a span.
	t.moved(o.profile)
	if !o.trace.sampled {
		return
	}
	cfg := t.config.In(o.profile)
	if t.held >= max(cfg.GetInt(langfuseconfig.Queue), 10) {
		t.countsOf(o.profile).Dropped++
		if t.told != nil && len(t.happened) < openOthers {
			t.happened = append(t.happened, Happened{Kind: HappenedDropped, Profile: o.profile, Count: 1})
		}
		return
	}
	t.held++
	t.waiting[o.profile] = append(t.waiting[o.profile], o)
	if len(t.waiting[o.profile]) >= max(cfg.GetInt(langfuseconfig.Batch), 1) {
		t.nudge()
	}
}

// nudge wakes the exporter loop.
func (t *Traces) nudge() {
	select {
	case t.wake <- struct{}{}:
	default:
	}
}

// Move re-keys queued observations, retry batches, counts, and open turns from old to renamed after a profile rename.
func (t *Traces) Move(old, renamed string) {
	if old == "" || renamed == "" || old == renamed {
		return
	}
	var oldSpool, newSpool string
	if t.config != nil {
		oldSpool = spoolFolder(t.config.In(old))
		newSpool = spoolFolder(t.config.In(renamed))
	}
	defer t.moved(renamed)
	defer t.moved(old)
	t.mu.Lock()
	defer t.mu.Unlock()
	if waiting := t.waiting[old]; len(waiting) > 0 {
		for _, o := range waiting {
			o.profile = renamed
		}
		t.waiting[renamed] = append(t.waiting[renamed], waiting...)
		delete(t.waiting, old)
	}
	if batches := t.batches[old]; len(batches) > 0 {
		if oldSpool != "" && newSpool != "" {
			for _, b := range batches {
				if b.file == "" {
					continue
				}
				if rel, err := filepath.Rel(oldSpool, b.file); err == nil && rel != ".." &&
					!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
					b.file = filepath.Join(newSpool, rel)
				}
			}
		}
		t.batches[renamed] = append(t.batches[renamed], batches...)
		delete(t.batches, old)
	}
	if c := t.counts[old]; c != nil {
		if dst := t.counts[renamed]; dst != nil {
			dst.Sent += c.Sent
			dst.Refused += c.Refused
			dst.Dropped += c.Dropped
			dst.Failures += c.Failures
			dst.Uploads += c.Uploads
			dst.UploadFails += c.UploadFails
			if c.Last.After(dst.Last) {
				dst.Last = c.Last
			}
			if c.Tried.After(dst.Tried) {
				dst.Tried, dst.Failure, dst.Keys = c.Tried, c.Failure, c.Keys
			}
		} else {
			t.counts[renamed] = c
		}
		delete(t.counts, old)
	}
	for _, open := range t.turns {
		if open.profile != old {
			continue
		}
		open.profile = renamed
		if open.root != nil {
			open.root.profile = renamed
		}
		for _, o := range open.calls {
			o.profile = renamed
		}
		for _, o := range open.tools {
			o.profile = renamed
		}
		for _, queued := range open.queued {
			for _, o := range queued {
				o.profile = renamed
			}
		}
	}
	for _, sub := range t.subagents {
		if sub.obs != nil && sub.obs.profile == old {
			sub.obs.profile = renamed
		}
	}
	for _, o := range t.helpers {
		if o != nil && o.profile == old {
			o.profile = renamed
		}
	}
}

// Delete drops queued observations, retry batches, counts, and open turns for a deleted profile and adjusts held span counts.
func (t *Traces) Delete(name string) {
	if name == "" {
		return
	}
	defer t.moved(name)
	t.mu.Lock()
	defer t.mu.Unlock()
	dropped := len(t.waiting[name])
	for _, b := range t.batches[name] {
		dropped += len(b.spans)
	}
	delete(t.waiting, name)
	delete(t.batches, name)
	delete(t.counts, name)
	t.held = max(t.held-dropped, 0)
	for key, open := range t.turns {
		if open.profile == name {
			delete(t.turns, key)
		}
	}
	for key, sub := range t.subagents {
		if sub.obs != nil && sub.obs.profile == name {
			delete(t.subagents, key)
		}
	}
	for key, o := range t.helpers {
		if o != nil && o.profile == name {
			delete(t.helpers, key)
		}
	}
}
