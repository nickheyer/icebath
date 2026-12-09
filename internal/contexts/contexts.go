package contexts

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	launchconfig "github.com/nickheyer/icebath/v2/internal/launch/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Kind of context engine a plugin adds: what keeps a long session within the model's limit. Each session runs an engine of the kind
// the context.engine setting of its profile names
type Kind struct {
	Name  string
	Title string
	About string
	// Engine of one session
	New func() Engine
	// Tools the engine gives the model, offered while the profile's engine is of this kind. A call is handled by the engine of the
	// session that makes it, which then implements Handler
	Tools []tools.Def
}

// What an engine works with, given each time it is asked anything: the session, its settings and store, the helper models of the turn
// and the main model with its window
type Env struct {
	Config  *config.Config
	Session string
	Store   sessions.Store
	// Helper models of the session, routed from its main model. nil outside a turn
	Aux   *auxiliary.Client
	Route provider.Route
	// Tokens the main model takes in at once, and those kept for its reply
	Window  int
	Reserve int
	// StartShare is the window share at which the main model's provider wants the session compacted, from what the provider states of the
	// model (provider.Facts.StartShare). It is 0 when the provider states no share.
	StartShare float64
	// Tokens a model takes in at once as icebath knows them, such as the summarising model's. nil where nothing is known of models
	Measure func(ctx context.Context, route provider.Route) int
	// Counts tokens for the main model with its own tokenizer where one is at hand. nil where nothing counts them
	Tokens Counter
	// Time zone the dates a summary is anchored on are told in
	Location *time.Location
	// The provider compacts the session itself, so nothing is to be prepared for a compaction here
	Native bool
	// The session ends with its turn, such as a one-shot run or a scheduled job
	Ending bool
	// Tells the user how the work goes, such as a summary that failed and fell back. nil where nobody watches
	Notify func(text string)
	// Called as the work makes headway, such as each piece of a summary streamed, for the deadline that gives up a stalled compression
	Progress func()
}

// One compression of a session's messages
type Request struct {
	// Messages the model is sent now, oldest first, the system prompt left out
	Messages []*sessionsv1.Message
	// Size of the request in tokens as last measured, 0 when not known
	Tokens int
	// What the summary should keep above all, as the user asked
	Focus string
	// Asked for by the user: the trigger, the backoffs and the guard against repeated useless compressions are not consulted
	Force bool
	// The cooldown after a failed summary is not consulted, as for a request the provider refused for its size
	Bypass bool
	// Keeps the smallest tail and summary the engine allows, for one manual run
	Aggressive bool
	// What a memory provider hands the summariser to keep, empty for nothing
	Memory string
	// The summary runs on the first entry of the summarising model's fallback chain, for a retry after the configured one stalled
	Entry bool
	// A summary built without the summariser stands in for its own, for a retry after the summariser stalled on every route
	Deterministic bool
}

// How a compression the engine made came to an end once the agent was done with it
type Outcome struct {
	// Its messages were stored in place of the session's
	Stored bool
	// It was refused before it was stored, as it would have grown the transcript
	Refused bool
	// It came back the same as the messages it was given, so nothing was stored
	Unchanged bool
	// Storing it failed this way. Empty when it did not
	Failure string
	// Rough size of the request right after it was stored
	Tokens int
}

// What a compression came to
type Result struct {
	// Messages in place of the request's. Its own when nothing changed
	Messages []*sessionsv1.Message
	// The engine kept every message as it was, the summary having failed in a way that must not lose context
	Aborted bool
	// A summary built without the summariser stood in for its own, and how many messages it dropped
	Fallback bool
	Dropped  int
	// The summariser was not asked, the middle being too small or the summariser benched after repeated fallbacks
	Skipped bool
	// Why the summary failed, empty when it did not
	Failure string
	// Summarising model that failed before the main model stood in, and how. Empty when none did
	AuxModel   string
	AuxFailure string
	// Tool results the pass pruned before summarising
	Pruned int
	// Seconds before the engine compresses again after a failure, 0 for none
	Cooldown float64
	// What the attempt did, for the record of compressions
	Record Record
}

// Content free record of one compression attempt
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
}

// Figures of an engine for the views of a session's context
type Status struct {
	// Tokens the newest request held as the provider counted them, the window and the trigger
	Prompt    int
	Window    int
	Threshold int
	// Share of the window the trigger is set at
	Percent float64
	// Compressions of the session so far
	Compressions int
	// Share of its size the last compression saved
	Savings float64
	// The prompt size is the provider's own count rather than an estimate
	Measured bool
	// Why compression is held off now, empty when it isn't
	Blocked string
	// A compaction was stored whose first real count is still awaited, and the rough size it left; 0 before any
	Awaiting bool
	After    int
	// Share of the trigger a compaction aims to leave, which a session resumed after a pause must be over to be compacted
	Target float64
	// More lines the engine shows about itself
	Lines []string
}

// Context engine of one session. Embed Base for the methods an engine leaves to their defaults
type Engine interface {
	// Takes the session's model, window and settings: as a turn starts, and as the model or what is known of its window changes
	Bind(env *Env)
	// Told a turn starts with the messages the model is sent
	Turn(messages []*sessionsv1.Message)
	// Takes what the newest call of the main model took, nil when the provider said nothing of it. Whether it confirms a compression of
	// the turn cleared the trigger, so the turn may compress again
	Observe(usage *provider.Usage) bool
	// Whether a request of that many tokens is to be compressed now, and when it should be but is held off, why
	Due(tokens int) (bool, string)
	// Whether a rough estimate over the trigger waits for the provider's own count of the next request before compressing
	Defer(tokens int) bool
	// Whether the engine asks for a compression below the trigger, for an engine that keeps its own budget
	Maintain(messages []*sessionsv1.Message) bool
	// Whether the messages hold anything between what is always kept to compress
	Compressible(messages []*sessionsv1.Message) bool
	// The messages compressed
	Compress(ctx context.Context, env *Env, request *Request) (*Result, error)
	// The messages with old tool results cut down without summarising, how many were, and the model settings the session stores with them
	// in the same write: each key with its value, a nil value removing the key. The same messages, 0 and nil when none was
	Prune(ctx context.Context, env *Env, messages []*sessionsv1.Message, tokens int) ([]*sessionsv1.Message, int, map[string]any)
	// Told how the messages of the last Prune that cut any down came to an end: whether they were stored, and whether the settings it gave
	// were stored in the same write
	Pruned(stored, kept bool)
	// Messages the request is to carry in place of those given, picked from the session's messages. nil keeps them
	Select(request, conversation []*sessionsv1.Message, incoming *sessionsv1.Message, budget int) []*sessionsv1.Message
	// Starts work ahead of the next compression, such as a summary prepared in the background, once the session nears the trigger
	Prepare(ctx context.Context, env *Env, messages []*sessionsv1.Message, origin string)
	// Told a turn ended with the messages it left. A result to store in their place, such as one more exchange folded into a running
	// summary, nil for none
	Finished(ctx context.Context, env *Env, messages []*sessionsv1.Message) (*Result, error)
	// Status line shown while the engine compresses in the phase, from the default given. Empty shows none
	Announce(phase, text string) string
	// Told how the result of the last Compress came to an end
	Settled(outcome Outcome)
	// Told the last compression was given up for want of progress or time, the kind saying which, so the next one waits longer
	TimedOut(failure, kind string, idle time.Duration)
	// Told a compression was stored, the session going on as next, which differs from previous when it was continued in a new session
	Compressed(previous, next string)
	// Session start and end
	Start(env *Env)
	End(messages []*sessionsv1.Message)
	Status() Status
}

// Engine that handles the calls of the tools of its kind
type Handler interface {
	Handle(ctx context.Context, call *tools.Call) string
}

// Engine that can shrink a compression that came out larger than what it replaces, toward the size given. nil when it can't
type Salvager interface {
	Salvage(original, candidate []*sessionsv1.Message, budget int) []*sessionsv1.Message
}

// Engine whose attempt can be put back as it was, for a compression given up before it was stored
type Snapshotter interface {
	Snapshot() func()
}

type Registrant interface {
	Kinds() []Kind
}

// Registrant whose kinds come and go as it runs, such as those the extensions of a profile register: its Kinds has none, and the kinds it
// offers a profile are read again on every look, one of a name a fixed kind has left out. Reading them reads no setting and starts nothing
type Live interface {
	Registrant
	Live(profile string) []Kind
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Contexts
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host the registry is nested in, through which the agent reaches the engines of its sessions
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

// Kind registered under the name, of the fixed ones
func (r *Registry) Kind(name string) (Kind, bool) {
	for _, kind := range r.Kinds() {
		if kind.Name == name {
			return kind, true
		}
	}
	return Kind{}, false
}

// Kinds the live registrants offer the profile now, those of the registries nested in this one among them
func (r *Registry) Live(profile string) []Kind {
	var kinds []Kind
	for _, registrant := range r.registrants {
		if live, ok := registrant.(Live); ok {
			kinds = append(kinds, live.Live(profile)...)
		}
	}
	return kinds
}

// Kinds the profile of the settings may run: the fixed ones in the order plugins brought them, then those the live registrants offer it,
// of two of one name the first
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

// Kind of the name the profile of the settings may run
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
	// Settings of this process, whose profile the giving back of memory for a quiet reads
	config *config.Config
	// The memory this process gave back to the system, and the quiet that waits for
	trims trimmer
	mu    sync.Mutex
	// Engines of the sessions running here, by session
	live map[string]live
	// What the memory service of a profile keeps of what a compaction of a session is about to fold away, and whether it keeps a durable
	// checkpoint. nil before memory hands them over
	checkpoint  func(ctx context.Context, cfg *config.Config, session string, folded []*sessionsv1.Message, required bool) (string, error)
	checkpoints func(cfg *config.Config) bool
}

// Engine of a session with the kind it was made from
type live struct {
	kind   string
	engine Engine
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

// Takes what the memory service of a profile keeps of what a compaction of a session is about to fold away, which a compaction asks for,
// and whether the service keeps a durable checkpoint
func (c *Contexts) Remembering(checkpoint func(ctx context.Context, cfg *config.Config, session string, folded []*sessionsv1.Message,
	required bool) (string, error), checkpoints func(cfg *config.Config) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.checkpoint, c.checkpoints = checkpoint, checkpoints
}

// What the memory service of the profile of the settings keeps of the messages a compaction of the session is about to fold away: what it
// hands the summary to keep, empty for nothing. With required, a service that keeps no durable checkpoint, or that failed to, is refused in
// words, which stops the compaction
func (c *Contexts) Remembered(ctx context.Context, cfg *config.Config, session string, folded []*sessionsv1.Message, required bool) (string,
	error) {
	c.mu.Lock()
	checkpoint := c.checkpoint
	c.mu.Unlock()
	if checkpoint == nil {
		if required {
			return "", errors.New("No memory service can save a session checkpoint, so the session is not summarized while Require a checkpoint is on. " +
				"Turn Require a checkpoint off in /settings.")
		}
		return "", nil
	}
	return checkpoint(ctx, cfg, session, folded, required)
}

// Whether the memory service of the profile of the settings saves a checkpoint of a session before it is compacted
func (c *Contexts) Checkpointed(cfg *config.Config) bool {
	c.mu.Lock()
	checkpoints := c.checkpoints
	c.mu.Unlock()
	return checkpoints != nil && checkpoints(cfg)
}

// Adds a registrant. A registry nested in the host reaches it through Host
func (c *Contexts) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = c
	}
	c.Registry.Register(registrant)
}

// Kind the settings name for new sessions, the built-in one when they name none registered or the session runs in safe mode, which leaves
// the engines of plugins out. Whether it was the one named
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

// Engine of the session, made of the kind its settings name the first time it is asked for. nil when no kind is registered
func (c *Contexts) Open(env *Env) Engine {
	c.mu.Lock()
	defer c.mu.Unlock()
	if held, ok := c.live[env.Session]; ok {
		return held.engine
	}
	kind, _ := c.Selected(env.Config)
	if kind.New == nil {
		return nil
	}
	engine := kind.New()
	c.live[env.Session] = live{kind: kind.Name, engine: engine}
	engine.Bind(env)
	engine.Start(env)
	return engine
}

// Engine of a session running here, nil when none runs
func (c *Contexts) Engine(session string) Engine {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.live[session].engine
}

// Moves a session's engine to the session it goes on as, after its compression continued it in a new one
func (c *Contexts) Move(previous, next string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if held, ok := c.live[previous]; ok {
		delete(c.live, previous)
		c.live[next] = held
	}
}

// Ends the session's engine with the messages it was left with, once the session is closed here
func (c *Contexts) Close(session string, messages []*sessionsv1.Message) {
	c.mu.Lock()
	held, ok := c.live[session]
	delete(c.live, session)
	c.mu.Unlock()
	if ok {
		held.engine.End(messages)
	}
}

// Kind a session's engine was made from, empty when none runs
func (c *Contexts) kindOf(session string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.live[session].kind
}

// Base is the behaviour an engine leaves to the defaults, embedded by engines
type Base struct{}

func (Base) Defer(int) bool                          { return false }
func (Base) Maintain([]*sessionsv1.Message) bool     { return false }
func (Base) Compressible([]*sessionsv1.Message) bool { return true }
func (Base) Prune(_ context.Context, _ *Env, messages []*sessionsv1.Message, _ int) ([]*sessionsv1.Message, int, map[string]any) {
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

// Whether the kind offers a tool of the name
func (k Kind) offers(name string) bool {
	return slices.ContainsFunc(k.Tools, func(def tools.Def) bool { return def.Name == name })
}
