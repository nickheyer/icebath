// Package memory manages per-profile persistent notes (MEMORY.md and USER.md),
// staged write approvals, external memory services, and the learning journey.
package memory

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Kind describes a pluggable external memory service selected via memory.service.
type Kind struct {
	// Name is the settings namespace (memory.<name>) and memory.service value.
	Name  string
	Title string
	About string
	// Site is the URL for obtaining an account or API key.
	Site string
	// Program is the optional package name of the service's program, which choosing the service installs and /programs install
	// installs by name.
	Program string
	// Settings lists the config keys of the service, which its setup asks for, secret keys among them.
	Settings []string
	// Lacks returns a user-facing description of missing requirements (such as an API key), or "" when ready.
	Lacks func(cfg *config.Config) string
	// Tools lists extra tools exposed to the model while this service is active (dispatched via Handler).
	Tools []tools.Def
	// Prompt returns system prompt instructions for this service from profile settings without opening it, or nil.
	Prompt func(cfg *config.Config) string
	// Open initializes the service instance using profile-level configuration.
	Open func(cfg *config.Config) (Service, error)
	// Checkpoints indicates whether the service supports durable pre-compaction checkpoints.
	Checkpoints bool
}

// Exchange pairs a user message with the agent's final response in a turn.
type Exchange struct {
	User, Assistant string
}

// Service defines the lifecycle hooks for a profile-scoped external memory service.
// Implementations may also satisfy Handler, Checkpointer, Starter, Queuer, and Delegator.
type Service interface {
	// Recall retrieves relevant memory for ask (user message plus optional rewritten query). Returns "" when nothing applies.
	Recall(ctx context.Context, session string, ask Ask) (string, error)
	// Sync records a completed exchange.
	Sync(ctx context.Context, session string, turn Exchange) error
	// Ended notifies the service when a session closes with its full conversation.
	Ended(ctx context.Context, session string, conversation []Exchange) error
	// Compacted notifies the service after session history is compacted.
	Compacted(ctx context.Context, session string, conversation []Exchange) error
	// Wrote mirrors an update to the built-in note files.
	Wrote(ctx context.Context, session string, write Write) error
	// Close flushes pending work and releases resources.
	Close() error
}

// Handler executes tool calls defined by a Service's Kind.
type Handler interface {
	Handle(ctx context.Context, call *tools.Call) string
}

// Checkpointer saves a durable summary of messages about to be compacted and returns text to retain in the summary.
// When required is true, a failure aborts compaction, or failures are logged and ignored otherwise.
type Checkpointer interface {
	Checkpoint(ctx context.Context, session string, conversation []Exchange, required bool) (string, error)
}

// Write describes a change applied to built-in notes.
type Write struct {
	Action, Target, Content string
}

// Registrant provides static external memory service kinds.
type Registrant interface {
	Kinds() []Kind
}

// Live is a Registrant with available kinds queried dynamically per profile without starting services.
type Live interface {
	Registrant
	Live(profile string) []Kind
}

type Registry struct {
	registrants []Registrant
	// host is the parent Memory instance, or nil on the root registry.
	host *Memory
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host returns the parent Memory instance for this registry.
func (r *Registry) Host() *Memory {
	return r.host
}

// StoreOf builds a Store for cfg's profile backed by the parent Memory host's threat scanner.
func (r *Registry) StoreOf(cfg *config.Config) *Store {
	if r == nil {
		return storeOf(cfg)
	}
	return r.host.StoreOf(cfg)
}

// Kinds returns all statically registered memory service kinds in registration order.
func (r *Registry) Kinds() []Kind {
	var kinds []Kind
	for _, registrant := range r.registrants {
		kinds = append(kinds, registrant.Kinds()...)
	}
	return kinds
}

// Kind looks up a statically registered kind by name.
func (r *Registry) Kind(name string) (Kind, bool) {
	for _, kind := range r.Kinds() {
		if kind.Name == name {
			return kind, true
		}
	}
	return Kind{}, false
}

// Live returns dynamic service kinds currently offered for profile.
func (r *Registry) Live(profile string) []Kind {
	var kinds []Kind
	for _, registrant := range r.registrants {
		if live, ok := registrant.(Live); ok {
			kinds = append(kinds, live.Live(profile)...)
		}
	}
	return kinds
}

// Return all service kinds available to cfg's profile, deduplicated by name with static kinds taking precedence.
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

// KindOf looks up a service kind by name among those available to cfg's profile.
func (r *Registry) KindOf(cfg *config.Config, name string) (Kind, bool) {
	for _, kind := range r.Of(cfg) {
		if kind.Name == name {
			return kind, true
		}
	}
	return Kind{}, false
}

// Memory coordinates external memory service instances, session lifecycle hooks, and review scheduling across profiles.
type Memory struct {
	Registry
	moments
	config   *config.Config
	sessions *sessions.Sessions
	skills   *skills.Skills
	mu       sync.Mutex
	// open tracks active service instances keyed by profile.
	open map[string]opened
	// closed prevents opening new services or starting new background work.
	closed bool
	// reviewer evaluates end-of-turn self-learning review triggers once installed.
	reviewer atomic.Pointer[Reviewer]
	// prompts supplies the declared-variable threat scanner once Screening wires it at startup.
	prompts atomic.Pointer[prompt.Prompt]
	// packages installs a chosen service's program, and tools reports whether the memory tool is offered; both are handed over at startup.
	packages *packages.Packages
	tools    *tools.Registry
}

type opened struct {
	name    string
	service Service
}

// New constructs a Memory coordinator backed by cfg, session stores, and skill stores.
func New(cfg *config.Config, stores *sessions.Sessions, skillset *skills.Skills) *Memory {
	m := &Memory{config: cfg, sessions: stores, skills: skillset, open: map[string]opened{}}
	m.recalls, m.calls, m.workers, m.asked = newGate(), newGate(), map[string]*worker{}, map[string]Ask{}
	m.Registry.host = m
	memoryconfig.Register(cfg, m.options)
	return m
}

// Register adds a memory service registrant and binds nested registries to this host.
func (m *Memory) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = m
	}
	m.Registry.Register(registrant)
}

// options builds config options for all memory services available to values' profile.
func (m *Memory) options(values *config.Config) []config.Option {
	var options []config.Option
	for _, kind := range m.Of(values) {
		options = append(options, config.Option{Value: kind.Name, Title: kind.Title, About: kind.About})
	}
	return options
}

// Own returns the base profile Config without session-level overrides.
func (m *Memory) Own(cfg *config.Config) *config.Config {
	return m.config.In(cfg.Profile())
}

// Uses returns the configured and ready external memory Kind for cfg's profile, or false if none is active. A hosted profile never
// uses one, since its services would run on this computer.
func (m *Memory) Uses(cfg *config.Config) (Kind, bool) {
	if Hosted(cfg) {
		return Kind{}, false
	}
	own := m.Own(cfg)
	kind, ok := m.KindOf(own, own.GetString(memoryconfig.Service))
	if !ok || kind.Lacks != nil && kind.Lacks(own) != "" {
		return Kind{}, false
	}
	return kind, true
}

// Service returns (lazily opening) the external memory Service for cfg's profile, or false if disabled, unready, or closed.
func (m *Memory) Service(cfg *config.Config) (Service, bool) {
	profile := cfg.Profile()
	kind, uses := m.Uses(cfg)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, false
	}
	if current, ok := m.open[profile]; ok {
		if uses && current.name == kind.Name {
			return current.service, true
		}
		delete(m.open, profile)
		// Close the displaced service after queued writes finish so operations remain ordered.
		if !m.later(cfg, writeTask, func(context.Context) { closeQuietly(current) }) {
			go closeQuietly(current)
		}
	}
	if !uses {
		return nil, false
	}
	service, err := kind.Open(m.Own(cfg))
	if err != nil {
		log.Warn().Str("service", kind.Name).Str("profile", profile).Err(err).Msg("failed to open memory service")
		return nil, false
	}
	m.open[profile] = opened{name: kind.Name, service: service}
	return service, true
}

func closeQuietly(o opened) {
	if err := o.service.Close(); err != nil {
		log.Debug().Str("service", o.name).Err(err).Msg("failed to close memory service")
	}
}

// Conversation loads session messages as user/assistant exchanges, verifying the session belongs to cfg's profile.
func (m *Memory) Conversation(ctx context.Context, cfg *config.Config, session string, view sessions.View) ([]Exchange, error) {
	store, err := m.sessions.Of(cfg)
	if err != nil {
		return nil, err
	}
	found, err := store.Get(ctx, session)
	if err != nil {
		return nil, err
	}
	if found.GetProfile() != cfg.Profile() {
		return nil, sessions.ErrNotFound
	}
	messages, err := store.Messages(ctx, session, view)
	if err != nil {
		return nil, err
	}
	return exchanges(messages), nil
}

// exchanges pairs each user message with the last assistant text message that follows it.
func exchanges(messages []*sessionsv1.Message) []Exchange {
	var out []Exchange
	for _, message := range messages {
		switch message.GetRole() {
		case sessionsv1.Role_ROLE_USER:
			out = append(out, Exchange{User: message.GetText()})
		case sessionsv1.Role_ROLE_ASSISTANT:
			if text := message.GetText(); text != "" && len(out) > 0 {
				out[len(out)-1].Assistant = text
			}
		}
	}
	return out
}

// Mirror asynchronously notifies the profile's external service of pinned built-in note updates.
func (m *Memory) Mirror(_ context.Context, cfg *config.Config, session, target string, ops []Op) {
	service, name, ok := m.serving(cfg)
	if !ok {
		return
	}
	writes := make([]Write, 0, len(ops))
	for _, op := range ops {
		before, after := op.Change()
		content := after
		if op.Action == OpRemove {
			content = before
		}
		writes = append(writes, Write{Action: op.Action, Target: target, Content: masked(content)})
	}
	m.later(cfg, writeTask, func(ctx context.Context) {
		for _, write := range writes {
			m.gated(cfg, name, "wrote", func() error { return service.Wrote(ctx, session, write) })
		}
	})
}

// Checkpoints reports whether the profile's active memory service supports pre-compaction checkpoints.
func (m *Memory) Checkpoints(cfg *config.Config) bool {
	kind, ok := m.Uses(cfg)
	return ok && kind.Checkpoints
}

// RecallStatus summarizes the count and display label from a service's most recent recall.
type RecallStatus struct {
	Label string
	Count int
}

// Reporter is implemented by services that report detailed recall counts per session.
type Reporter interface {
	RecallStatus(session string) (RecallStatus, bool)
}

// Recalled returns a status line summarizing recalled memory for session, or "" if no service is active.
func (m *Memory) Recalled(cfg *config.Config, session string) string {
	service, ok := m.Service(cfg)
	if !ok {
		return ""
	}
	kind, _ := m.Uses(cfg)
	label, count := cmp.Or(kind.Title, kind.Name), 0
	if reporter, reports := service.(Reporter); reports {
		var status RecallStatus
		var told bool
		recovered(func() { status, told = reporter.RecallStatus(session) })
		if told {
			label, count = cmp.Or(strings.TrimSpace(status.Label), label), status.Count
		}
	}
	if count > 0 {
		return label + ": recalled " + strs.Count(count, "memory")
	}
	return label + ": recalled relevant memory"
}

// Reviewer determines per-turn review cadence signals based on session source and offered tool names.
type Reviewer interface {
	Review(cfg *config.Config, session, source string, offered []string) hooks.ReviewSignals
}

// Reviewing installs the review cadence evaluator.
func (m *Memory) Reviewing(r Reviewer) {
	m.reviewer.Store(&r)
}

// Screening connects the prompt host so built-in note stores screen entries with its declared-variable threat scanner.
func (m *Memory) Screening(pm *prompt.Prompt) {
	m.prompts.Store(pm)
}

// scanner returns the prompt host's threat scanner when Screening was wired, or nil for the base scanner.
func (m *Memory) scanner() *prompt.Scanner {
	if m == nil {
		return nil
	}
	if pm := m.prompts.Load(); pm != nil {
		return pm.Scanner()
	}
	return nil
}

// StoreOf builds a Store configured for cfg's profile and backed by this host's threat scanner.
func (m *Memory) StoreOf(cfg *config.Config) *Store {
	s := storeOf(cfg)
	s.scans = m.scanner()
	return s
}

// Review returns the review signals for a completed turn, or false if no Reviewer is registered.
func (m *Memory) Review(cfg *config.Config, session, source string, offered []string) (hooks.ReviewSignals, bool) {
	r := m.reviewer.Load()
	if r == nil || *r == nil {
		return hooks.ReviewSignals{}, false
	}
	return (*r).Review(cfg, session, source, offered), true
}

// Close drains queued service work (up to 5s), closes all open services, and rejects future openings.
func (m *Memory) Close() error {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	m.drain()
	m.mu.Lock()
	open := m.open
	m.open = map[string]opened{}
	m.mu.Unlock()
	var errs []error
	for _, o := range open {
		errs = append(errs, o.service.Close())
	}
	return errors.Join(errs...)
}
