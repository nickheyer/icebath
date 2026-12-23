package contexts

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	launchconfig "github.com/lotekrelay/icebath/v2/internal/launch/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Kind defines a pluggable context engine selectable via context.engine.
type Kind struct {
	Name  string
	Title string
	About string
	// New constructs a session Engine instance.
	New func() Engine
	// Tools lists model tools exposed when this engine kind is active and routed to engines implementing Handler.
	Tools []tools.Def
	// Task specifies the helper model task used for summarization (bounding call timeouts), or "" if none.
	Task string
}

// Env provides session, settings, model, and callback dependencies to a context Engine.
type Env struct {
	Config  *config.Config
	Session string
	Store   sessions.Store
	// Aux routes helper model calls for the session, or nil outside a turn.
	Aux   *auxiliary.Client
	Route provider.Route
	// Window is the model's total context window; Reserve is the output token reservation.
	Window  int
	Reserve int
	// StartShare is the provider-declared context share threshold for compaction (0 if unspecified).
	StartShare float64
	// Measure returns a model's context window size, or nil when model metadata is unavailable.
	Measure func(ctx context.Context, route provider.Route) int
	// Tokens provides an exact model tokenizer when available.
	Tokens Counter
	// Location sets the timezone for timestamps embedded in summaries.
	Location *time.Location
	// Native indicates the provider handles compaction natively.
	Native bool
	// Ending indicates the session terminates after the current turn (e.g. single-turn or scheduled runs).
	Ending bool
	// Notify displays progress or fallback notices to the user, or nil when unattended.
	Notify func(text string)
	// Progress signals incremental compression activity to extend stall deadlines.
	Progress func()
	// Reading extends stall deadlines by the prompt prefill duration reported by local servers.
	Reading func(spent time.Duration)
	// Image tracks the learned per-image token cost for the session, defaulting to provider.ImageTokens when nil.
	Image *ImageCost
	// Replayed stores wire-reported reasoning token counts aligned with request messages, or nil to price only the newest reply.
	Replayed []int
	// Summary formats a pruned tool result into a short summary line, or nil outside a turn.
	Summary func(tool string, args map[string]any, content string, length, lines int) (string, bool)
	// Tools is the session's tool environment, which decides where a prune or compaction archives the tool output it shortens and
	// how read_file reaches the archive (host files, a sandbox, a hosted profile), or nil for host files.
	Tools *tools.Env
}

// Pruning configures old tool-result pruning.
type Pruning struct {
	// Cold indicates the provider prompt cache has expired, allowing pruning without a threshold trigger.
	Cold bool
	// TurnStart is the index of the active turn's user message (left unpruned), or -1 if no turn is active.
	TurnStart int
}

// Running restores the active turn messages from original onto pruned and reports the number of restored messages.
// Returns false if TurnStart does not point to a user message or slice lengths differ.
func (p Pruning) Running(original, pruned []*sessionsv1.Message) ([]*sessionsv1.Message, int, bool) {
	if p.TurnStart < 0 {
		return pruned, 0, true
	}
	if p.TurnStart >= len(original) || original[p.TurnStart].GetRole() != sessionsv1.Role_ROLE_USER || len(pruned) != len(original) {
		return nil, 0, false
	}
	kept := slices.Clone(pruned)
	restored := 0
	for i := p.TurnStart; i < len(original); i++ {
		if kept[i] != original[i] && !proto.Equal(kept[i], original[i]) {
			restored++
		}
		kept[i] = original[i]
	}
	return kept, restored, true
}

// Request describes a session compaction request.
type Request struct {
	// Messages currently sent to the model (oldest first, excluding the system prompt).
	Messages []*sessionsv1.Message
	// Tokens is the last measured request size, or 0 if unknown.
	Tokens int
	// Focus specifies user-requested topics to prioritize in the summary.
	Focus string
	// Force bypasses thresholds, cooldowns, and anti-thrash guards for manual compaction.
	Force bool
	// Bypass skips failure cooldowns, e.g. after a provider size-overflow error.
	Bypass bool
	// Aggressive shrinks the preserved tail and summary budget to the minimum allowed.
	Aggressive bool
	// Memory provides durable checkpoint notes from a memory provider.
	Memory string
	// Entry forces summarization onto the first fallback route after a stall.
	Entry bool
	// Deterministic requests a non-LLM fallback summary after all summarizer routes stall.
	Deterministic bool
}

// Outcome reports how a compaction or turn-end rewrite completed in storage.
type Outcome struct {
	// Stored indicates the rewritten messages were committed to the session store.
	Stored bool
	// Refused indicates the rewrite was rejected because it would grow the transcript.
	Refused bool
	// Unchanged indicates the engine produced the same messages, so nothing was written.
	Unchanged bool
	// Failure describes any storage error.
	Failure string
	// Stale indicates storage failed because the session messages changed concurrently.
	Stale bool
	// Size records the estimated token size and image price immediately after commit.
	Size Sized
	// Finished indicates the outcome corresponds to a turn-end Finished rewrite rather than Compress.
	Finished bool
	// Elsewhere indicates the compaction was committed by another engine instance.
	Elsewhere bool
}

// Result contains the output and telemetry of a Compress or Finished call.
type Result struct {
	// Messages contains the compacted transcript, or the input messages if unchanged.
	Messages []*sessionsv1.Message
	// Aborted indicates all messages were preserved after a summary failure.
	Aborted bool
	// Fallback indicates deterministic fallback was used, dropping Dropped messages.
	Fallback bool
	Dropped  int
	// Skipped indicates the summarizer was bypassed (middle too small or benched after repeated fallbacks).
	Skipped bool
	// Failure stores the failure message, if any.
	Failure string
	// AuxModel and AuxFailure record the helper model that failed before main-model fallback.
	AuxModel   string
	AuxFailure string
	// Pruned counts tool results trimmed before summarization.
	Pruned int
	// Cooldown is the retry delay in seconds after a failure, or 0.
	Cooldown float64
	// Record stores content-free telemetry for the compression attempt.
	Record Record
}

// Record stores content-free telemetry for a single compression attempt.
type Record struct {
	Attempt     string
	Trigger     string
	Method      string
	Failure     string
	Window      int
	Threshold   int
	Before      int
	After       int
	Middle      int
	Head        int
	Tail        int
	Messages    int
	Left        int
	Prepared    bool
	AuxModel    string
	AuxProvider string
	// Main model identity and estimated token count at attempt start.
	MainProvider string
	MainModel    string
	Estimated    int
	// Overflow records the provider refusal reason that triggered recovery, if any.
	Overflow string
	// Skips, Dropped, and Reasoning record skipped summaries, dropped messages, and pruned reasoning items.
	Skips     int
	Dropped   int
	Reasoning int
	// Focus and Fallback record user focus usage and main-model fallback.
	Focus    bool
	Fallback bool
	// Summarizer token metrics and remaining context headroom.
	AuxPrompt  int
	AuxReserve int
	AuxWindow  int
	FitMargin  int
	// Phase durations for summarization and commit.
	AuxCall       time.Duration
	PromptBuild   time.Duration
	FirstProgress time.Duration
	Generation    time.Duration
	QueueWait     time.Duration
	Commit        time.Duration
	// Character and record sampling counts for the summary prompt.
	Input          int
	Sampled        int
	Omitted        int
	Records        int
	SampledRecords int
	Elided         int
}

// Status reports context engine metrics for a session's state and the status report.
type Status struct {
	// Prompt, Window, and Threshold report token counts and the compaction trigger.
	Prompt    int
	Window    int
	Threshold int
	// Percent is the trigger share of Window.
	Percent float64
	// Compressions counts completed compactions in this session.
	Compressions int
	// Savings is the fractional size reduction from the last compaction.
	Savings float64
	// Measured indicates Prompt is provider-reported rather than estimated.
	Measured bool
	// Blocked explains why compaction is currently deferred, or "".
	Blocked string
	// Awaiting indicates a post-compaction estimated After size is awaiting its first provider token count.
	Awaiting bool
	After    int
	// Target is the fractional threshold used to evaluate resumed sessions.
	Target float64
	// LastPrompt is the latest provider-reported prompt count, or -1 immediately after compaction.
	LastPrompt int
	// Baseline is the estimated size after the last compaction; Floor is the minimum growth required before re-compacting.
	Baseline int
	Floor    int
	// Cooldown indicates compression is temporarily paused after a failure.
	Cooldown bool
	// Stalls counts consecutive summary timeouts/stalls since the last successful summary.
	Stalls int
	// Lines provides engine-specific status lines.
	Lines []string
}

// Engine manages context sizing, pruning, and compaction for a single session. Embed Base for default no-op methods.
type Engine interface {
	// Bind updates the engine with the current session model, window, and settings.
	Bind(env *Env)
	// Turn notifies the engine that a turn has started with messages.
	Turn(messages []*sessionsv1.Message)
	// Observe records provider usage for the latest model call and reports whether it confirms a turn compaction cleared the threshold.
	Observe(usage *provider.Usage) bool
	// Due reports whether tokens warrants compaction now, and any deferral reason when blocked.
	Due(ctx context.Context, tokens int) (bool, string)
	// Defer reports whether a rough estimate above threshold should wait for the next provider token count.
	Defer(tokens int) bool
	// Maintain reports whether the engine requests compaction below the standard threshold.
	Maintain(messages []*sessionsv1.Message) bool
	// Compressible reports whether messages contain enough middle history to compact.
	Compressible(messages []*sessionsv1.Message) bool
	// Compress compacts messages; stale cancelled calls may still finish without affecting newer runs.
	Compress(ctx context.Context, env *Env, request *Request) (*Result, error)
	// Prune trims old tool results without summarizing, returning updated messages, pruned count, and model-config updates.
	// Messages in the active turn (from Pruning.TurnStart) must remain untouched.
	Prune(ctx context.Context, env *Env, messages []*sessionsv1.Message, tokens int, how Pruning) ([]*sessionsv1.Message, int,
		map[string]any)
	// Pruned reports whether the last Prune messages and model-config updates were committed.
	Pruned(stored, kept bool)
	// Select chooses a subset of messages for the outgoing request, or returns nil to leave request as-is.
	Select(request, conversation []*sessionsv1.Message, incoming *sessionsv1.Message, budget int) []*sessionsv1.Message
	// Prepare starts background compaction preparation when approaching the threshold.
	Prepare(ctx context.Context, env *Env, messages []*sessionsv1.Message, origin string)
	// Finished optionally rewrites the transcript after a turn completes, or returns a status Result without messages.
	Finished(ctx context.Context, env *Env, messages []*sessionsv1.Message) (*Result, error)
	// Announce customizes the status line shown during compression phase, or returns "" to suppress it.
	Announce(phase, text string) string
	// Settled notifies the engine after Compress, Finished, or an external compaction finishes in storage.
	Settled(outcome Outcome)
	// TimedOut records a stalled or timed-out compression so subsequent attempts back off.
	TimedOut(failure, kind string, idle time.Duration)
	// Compressed notifies the engine when compaction committed and continued into next.
	Compressed(previous, next string)
	// Start and End mark session lifecycle boundaries.
	Start(env *Env)
	End(messages []*sessionsv1.Message)
	Status() Status
}

// Handler is optionally implemented by engines that handle their own tool calls.
type Handler interface {
	Handle(ctx context.Context, call *tools.Call) string
}

// Salvager is optionally implemented by engines that can shrink an oversized compaction candidate toward budget.
type Salvager interface {
	Salvage(original, candidate []*sessionsv1.Message, budget int) []*sessionsv1.Message
}

// Snapshotter is optionally implemented by engines that support rolling back state if an attempt is abandoned before commit.
type Snapshotter interface {
	Snapshot() func()
}

type Registrant interface {
	Kinds() []Kind
}

// Live is a Registrant that evaluates available engine kinds dynamically per profile without reading settings or starting services.
type Live interface {
	Registrant
	Live(profile string) []Kind
}

type Registry struct {
	registrants []Registrant
	// host is the parent Contexts coordinator when nested, or nil on the root Contexts.
	host *Contexts
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host returns the parent Contexts coordinator when nested.
func (r *Registry) Host() *Contexts {
	return r.host
}

func (r *Registry) Kinds() []Kind {
	var kinds []Kind
	for _, registrant := range r.registrants {
		kinds = append(kinds, registrant.Kinds()...)
	}
	return kinds
}

// Kind returns the static engine Kind registered under name.
func (r *Registry) Kind(name string) (Kind, bool) {
	for _, kind := range r.Kinds() {
		if kind.Name == name {
			return kind, true
		}
	}
	return Kind{}, false
}

// Live returns dynamic engine kinds available to profile.
func (r *Registry) Live(profile string) []Kind {
	var kinds []Kind
	for _, registrant := range r.registrants {
		if live, ok := registrant.(Live); ok {
			kinds = append(kinds, live.Live(profile)...)
		}
	}
	return kinds
}

// Registry.Of returns all engine kinds available to cfg, deduplicating by Name with static kinds taking precedence.
func (r *Registry) Of(cfg *config.Config) []Kind {
	kinds := r.Kinds()
	seen := map[string]bool{}
	for _, kind := range kinds {
		seen[kind.Name] = true
	}
	for _, kind := range r.Live(cfg.Profile()) {
		if !seen[kind.Name] {
			seen[kind.Name] = true
			kinds = append(kinds, kind)
		}
	}
	return kinds
}

// KindOf resolves the engine Kind named name for cfg.
func (r *Registry) KindOf(cfg *config.Config, name string) (Kind, bool) {
	for _, kind := range r.Of(cfg) {
		if kind.Name == name {
			return kind, true
		}
	}
	return Kind{}, false
}

type Contexts struct {
	Registry
	// config is the process config used by idle memory trimming.
	config *config.Config
	// trims tracks Go heap memory release state and idle timers.
	trims trimmer
	mu    sync.Mutex
	// live maps active session IDs to their context engine instances.
	live map[string]live
	// checkpoint and checkpoints integrate with the durable memory checkpoint service.
	checkpoint  func(ctx context.Context, cfg *config.Config, session string, folded []*sessionsv1.Message, required bool) (string, error)
	checkpoints func(cfg *config.Config) bool
}

// live pairs a running Engine with its kind name and initialization barrier.
type live struct {
	kind   string
	engine Engine
	ready  chan struct{}
}

func New(cfg *config.Config, toolset *tools.Registry) *Contexts {
	c := &Contexts{config: cfg, live: map[string]live{}}
	c.Registry.host = c
	contextsconfig.Register(cfg, func(values *config.Config) []config.Option {
		var options []config.Option
		for _, kind := range c.Of(values) {
			options = append(options, config.Option{Value: kind.Name, Title: kind.Title, About: kind.About})
		}
		return options
	})
	toolset.Register(&engineTools{host: c, profiles: map[string]bool{}})
	return c
}

// Remembering registers callbacks for saving durable memory checkpoints before compaction and querying checkpoint availability.
func (c *Contexts) Remembering(checkpoint func(ctx context.Context, cfg *config.Config, session string, folded []*sessionsv1.Message,
	required bool) (string, error), checkpoints func(cfg *config.Config) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.checkpoint, c.checkpoints = checkpoint, checkpoints
}

// Remembered saves a memory checkpoint of folded messages before compaction, returning an error if required is true and unavailable.
func (c *Contexts) Remembered(ctx context.Context, cfg *config.Config, session string, folded []*sessionsv1.Message, required bool) (string,
	error) {
	c.mu.Lock()
	checkpoint := c.checkpoint
	c.mu.Unlock()
	if checkpoint == nil {
		if required {
			return "", errors.New("No memory service supports session checkpoints, so the session is not summarized while Require a checkpoint is enabled. " +
				"Turn off Require a checkpoint in /settings.")
		}
		return "", nil
	}
	return checkpoint(ctx, cfg, session, folded, required)
}

// Checkpointed reports whether cfg's memory service supports durable checkpoints before compaction.
func (c *Contexts) Checkpointed(cfg *config.Config) bool {
	c.mu.Lock()
	checkpoints := c.checkpoints
	c.mu.Unlock()
	return checkpoints != nil && checkpoints(cfg)
}

// Register adds a registrant, wiring nested Registry instances back to c.
func (c *Contexts) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = c
	}
	c.Registry.Register(registrant)
}

// Selected returns the configured engine Kind for cfg, falling back to the built-in compressor in safe mode or when unknown.
func (c *Contexts) Selected(cfg *config.Config) (Kind, bool) {
	name := cfg.GetString(contextsconfig.Engine)
	if cfg.GetBool(launchconfig.SafeMode) {
		name = contextsconfig.Compressor
	}
	if kind, ok := c.KindOf(cfg, name); ok {
		return kind, true
	}
	kind, ok := c.Kind(contextsconfig.Compressor)
	if !ok && len(c.Kinds()) > 0 {
		kind = c.Kinds()[0]
	}
	return kind, false
}

// Open returns the Engine for env.Session, creating and initializing it once on first access.
func (c *Contexts) Open(env *Env) Engine {
	if held, ok := c.held(env.Session); ok {
		return held
	}
	kind, _ := c.Selected(env.Config)
	if kind.New == nil {
		return nil
	}
	c.mu.Lock()
	if held, ok := c.live[env.Session]; ok {
		c.mu.Unlock()
		<-held.ready
		return held.engine
	}
	engine := kind.New()
	ready := make(chan struct{})
	c.live[env.Session] = live{kind: kind.Name, engine: engine, ready: ready}
	c.mu.Unlock()
	// Run Bind and Start outside c.mu so opening one session does not block others; concurrent callers wait on ready.
	defer close(ready)
	engine.Bind(env)
	engine.Start(env)
	return engine
}

// held waits for initialization and returns the running Engine for session, if any.
func (c *Contexts) held(session string) (Engine, bool) {
	c.mu.Lock()
	held, ok := c.live[session]
	c.mu.Unlock()
	if !ok {
		return nil, false
	}
	<-held.ready
	return held.engine, true
}

// Engine returns the active Engine for session, or nil if none is open.
func (c *Contexts) Engine(session string) Engine {
	engine, _ := c.held(session)
	return engine
}

// Move transfers a running session's engine entry from previous to next after a continuation compaction.
func (c *Contexts) Move(previous, next string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if held, ok := c.live[previous]; ok {
		delete(c.live, previous)
		c.live[next] = held
	}
}

// Close removes session's engine and calls End after any concurrent initialization finishes.
func (c *Contexts) Close(session string, messages []*sessionsv1.Message) {
	c.mu.Lock()
	held, ok := c.live[session]
	delete(c.live, session)
	c.mu.Unlock()
	if ok {
		<-held.ready
		held.engine.End(messages)
	}
}

// kindOf returns the kind name of the active engine for session, or "".
func (c *Contexts) kindOf(session string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.live[session].kind
}

// Base provides default no-op implementations for optional Engine methods.
type Base struct{}

func (Base) Defer(int) bool                          { return false }
func (Base) Maintain([]*sessionsv1.Message) bool     { return false }
func (Base) Compressible([]*sessionsv1.Message) bool { return true }
func (Base) Prune(_ context.Context, _ *Env, messages []*sessionsv1.Message, _ int, _ Pruning) ([]*sessionsv1.Message, int,
	map[string]any) {
	return messages, 0, nil
}
func (Base) Pruned(bool, bool) {}
func (Base) Select(_, _ []*sessionsv1.Message, _ *sessionsv1.Message, _ int) []*sessionsv1.Message {
	return nil
}
func (Base) Prepare(context.Context, *Env, []*sessionsv1.Message, string)           {}
func (Base) Finished(context.Context, *Env, []*sessionsv1.Message) (*Result, error) { return nil, nil }
func (Base) Announce(_, text string) string                                         { return text }
func (Base) Turn([]*sessionsv1.Message)                                             {}
func (Base) Settled(Outcome)                                                        {}
func (Base) TimedOut(string, string, time.Duration)                                 {}
func (Base) Compressed(string, string)                                              {}
func (Base) Start(*Env)                                                             {}
func (Base) End([]*sessionsv1.Message)                                              {}

// offers reports whether k defines a tool named name.
func (k Kind) offers(name string) bool {
	return slices.ContainsFunc(k.Tools, func(def tools.Def) bool { return def.Name == name })
}
