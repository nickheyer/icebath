package traces

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	langfuseconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// Most turns kept open at once, the one changed least lately ended past it, as alpha kept them
const openTurns = 256

// Most helper calls and subagents kept open at once, the oldest ended past it
const openOthers = 1024

// Name of the root of a turn's trace, which Langfuse shows the trace by
const turnName = "icebath turn"

// One observation of a trace as it is built: a span of OpenTelemetry once it is sent, what it holds kept as the hooks gave it until the
// service sends it, so the turn never waits on how it is masked, cut and written
type observation struct {
	profile string
	trace   *trace
	id      [8]byte
	// Observation it is under, zero for the root of its trace. The root's is one no span has, as alpha started it under a parent of none
	parent [8]byte
	// What Langfuse calls it and what kind it is: chain, generation, tool, agent or span
	name, kind string
	start, end time.Time
	// The root of its trace, which carries what the trace says of its input and output
	root bool
	// What went in and came out, and what more is known of it, as the hooks gave them
	input, output any
	metadata      map[string]any
	// WARNING or ERROR, and why, empty for an observation that went well
	level, status string
	// Of a generation: the model, what it was asked with, the tokens it took and their cost, when its first piece came
	model      string
	parameters map[string]any
	usage      map[string]int64
	cost       map[string]float64
	first      time.Time
	ended      bool
}

// What every observation of one trace says of the trace
type trace struct {
	id   [16]byte
	name string
	// Session the trace is grouped under in Langfuse, and the user it is of, empty for none
	session, user string
	tags          []string
	metadata      map[string]string
	// The trace is sent, as the share traced drew it
	sampled bool
	// What the trace took in and gave out, set on its root
	input, output any
}

// How sending went for one profile since this process started
type Counts struct {
	// Observations Langfuse took, those it refused, and those dropped unsent: the queue was full or their batch was tried for too long
	Sent, Refused, Dropped int64
	// Requests that failed, and media uploads that went and that failed
	Failures             int64
	Uploads, UploadFails int64
	// When Langfuse last took a batch, and when one was last tried
	Last, Tried time.Time
	// Why the last try failed, empty once one went. And whether Langfuse refused the keys
	Failure string
	Keys    bool
	// Observations waiting to be sent, in batches tried again, and batches kept on disk for the next start
	Waiting, Retrying, Spooled int
}

// Something that happened to the traces a profile sends, as monitoring is told it
type Happened struct {
	// refused (Langfuse refused the keys or the batch), failed (a send did not go), dropped (observations left unsent)
	Kind    string
	Profile string
	// Status Langfuse answered, zero when nothing answered
	Status int
	Count  int
}

// Kinds of what happened to the traces
const (
	HappenedRefused = "refused"
	HappenedFailed  = "failed"
	HappenedDropped = "dropped"
)

// The traces of this process: the turns, subagents and helper calls open now, the observations that ended and wait to be sent, the batches
// made of them and how sending went, for every profile this process runs sessions of
type Traces struct {
	config *config.Config
	runs   *runner.Runner

	mu        sync.Mutex
	turns     map[string]*turn
	subagents map[string]*subagent
	helpers   map[string]*observation
	// Observations that ended, by profile, before they are written into batches
	waiting map[string][]*observation
	// Batches written and not taken yet, by profile, oldest first
	batches map[string][]*batch
	// Observations waiting and in batches, which the queue bounds
	held   int
	counts map[string]*Counts
	// Wakes the service once a batch is full
	wake chan struct{}
	// Tells monitoring what happened, nil until it is handed over. And what happened under the lock, told once it is let go
	told     func(Happened)
	happened []Happened
}

func New(cfg *config.Config, runs *runner.Runner) *Traces {
	return &Traces{config: cfg, runs: runs, turns: map[string]*turn{}, subagents: map[string]*subagent{}, helpers: map[string]*observation{},
		waiting: map[string][]*observation{}, batches: map[string][]*batch{}, counts: map[string]*Counts{}, wake: make(chan struct{}, 1)}
}

// Hands over what tells monitoring what happened to the traces
func (t *Traces) Telling(tell func(Happened)) {
	t.mu.Lock()
	t.told = tell
	t.mu.Unlock()
}

// Tells monitoring what happened, and what happened under the lock since it was last told. Outside the lock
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

// Counts of the profile, made the first time. Under the lock
func (t *Traces) countsOf(profile string) *Counts {
	c := t.counts[profile]
	if c == nil {
		c = &Counts{}
		t.counts[profile] = c
	}
	return c
}

// How sending went for the profile since this process started, with what waits now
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

// Profiles that sent or tried to send traces since this process started, each with its counts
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

// Turns, subagents and helper calls open now, of every profile
func (t *Traces) Open() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.turns) + len(t.subagents) + len(t.helpers)
}

// Says a step of the tracing in the log: at info while the profile asks for each step, otherwise at debug
func say(target Target, profile, message string) {
	if target.Verbose {
		log.Info().Str("profile", profile).Msg("Langfuse: " + message)
		return
	}
	log.Debug().Str("profile", profile).Msg("Langfuse: " + message)
}

// Id of a trace drawn from what names it, the same each time, as alpha drew it: the first sixteen bytes of the SHA-256 of the seed
func traceID(seed string) [16]byte {
	sum := sha256.Sum256([]byte(seed))
	var id [16]byte
	copy(id[:], sum[:16])
	return id
}

// Id of an observation, drawn at random
func spanID() [8]byte {
	var id [8]byte
	rand.Read(id[:])
	return id
}

// Whether a trace of the id is sent at the share given, as OpenTelemetry's sampler by trace id draws it, so every observation of one trace
// is sent or none is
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

// Starts an observation under another of the same trace
func (o *observation) child(name, kind string, input any, metadata map[string]any) *observation {
	return &observation{profile: o.profile, trace: o.trace, id: spanID(), parent: o.id, name: name, kind: kind, start: time.Now(), input: input,
		metadata: metadata}
}

// Ends the observation and keeps it for the service, once. Under the lock
func (t *Traces) close(o *observation) {
	if o == nil || o.ended {
		return
	}
	o.ended = true
	if o.end.IsZero() {
		o.end = time.Now()
	}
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

// Wakes the service, which then sends what is due
func (t *Traces) nudge() {
	select {
	case t.wake <- struct{}{}:
	default:
	}
}
