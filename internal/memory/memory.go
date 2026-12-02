// Memory: what the agent keeps between sessions. The built-in notes of each profile, MEMORY.md and USER.md, with the writes that wait for
// the user; the outside memory services plugins bring, one of which a profile may use beside them; and the journey of what the agent
// learned across its notes and its skills
package memory

import (
	"context"
	"errors"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Kind of outside memory service a plugin brings, such as RetainDB. A profile uses the kind its memory.service setting names
type Kind struct {
	// Name of its settings, memory.<name>, and the value of memory.service that picks it
	Name  string
	Title string
	About string
	// Where an account or a key is had
	Site string
	// Package of the program the service runs, which installs from Programs; empty for none
	Program string
	// Keys of its settings the Memory screen shows on its page, the secret ones asked for when it is picked
	Settings []string
	// What it lacks for the profile in a person's words, such as its API key, read from the settings alone; empty when it can run
	Lacks func(cfg *config.Config) string
	// Tools it gives the model, offered while the profile uses the kind; a call is handled by the service open for the calling session's
	// profile, which then implements Handler
	Tools []tools.Def
	// Text of the system prompt about the service and its tools, read from the profile's own settings alone so building a prompt never opens
	// the service; nil for none
	Prompt func(cfg *config.Config) string
	// The service of the profile of the settings, which are the profile's own and never a session's
	Open func(cfg *config.Config) (Service, error)
	// Its service keeps a durable checkpoint of a session before the session's context is compacted, as a Checkpointer whose answer is kept
	// whenever it answers
	Checkpoints bool
}

// One exchange of a turn: what the user sent and what the agent answered
type Exchange struct {
	User, Assistant string
}

// Outside service open for one profile, which every session of the profile uses. What it may do besides is an ability of its own: Handler,
// Checkpointer, Starter, Queuer, Delegator
type Service interface {
	// What the service recalls for the turn's message, which the turn's message carries; empty for nothing. The ask holds the message and
	// the query memory is searched with, a question a helper model made of the message, the message itself when none was made
	Recall(ctx context.Context, session string, ask Ask) (string, error)
	// Keeps one finished exchange
	Sync(ctx context.Context, session string, turn Exchange) error
	// The session closed: what it wants to keep of the whole conversation
	Ended(ctx context.Context, session string, conversation []Exchange) error
	// The session's context was compacted, the conversation before it given, so what it holds is kept before it is folded away
	Compacted(ctx context.Context, session string, conversation []Exchange) error
	// The memory tool changed the built-in notes, which a service may mirror
	Wrote(ctx context.Context, session string, write Write) error
	// Lets go of what it holds, such as a queue of writes, waiting for them
	Close() error
}

// Service that handles the calls of the tools of its kind
type Handler interface {
	Handle(ctx context.Context, call *tools.Call) string
}

// Service told before a session's context is compacted, handed what is about to be folded away, the exchanges of the person and the agent
// alone, so it keeps what matters of it: what it hands the summary to keep, empty for nothing; alpha's on_pre_compress. A kind that
// Checkpoints keeps it durably whenever it answers, which a person's Require a checkpoint counts on: required says the settings ask for
// one before every compaction, so its failure stops the compaction. Another is asked as best it can, its failure let be
type Checkpointer interface {
	Checkpoint(ctx context.Context, session string, conversation []Exchange, required bool) (string, error)
}

// A change of the built-in notes
type Write struct {
	Action, Target, Content string
}

// What a memory plugin adds: kinds of outside service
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
	host *Memory
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host the registry is nested in, through which plugins reach the notes of each profile, the writes waiting and the outside service each
// profile uses
func (r *Registry) Host() *Memory {
	return r.host
}

// Kinds of outside service, in the order plugins brought them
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

// Kinds the profile of the settings may use: the fixed ones in the order plugins brought them, then those the live registrants offer it,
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

// Kind of the name the profile of the settings may use
func (r *Registry) KindOf(cfg *config.Config, name string) (Kind, bool) {
	for _, kind := range r.Of(cfg) {
		if kind.Name == name {
			return kind, true
		}
	}
	return Kind{}, false
}

// Memory of every profile: the kinds of outside service the plugins registered, the service open for each profile, and the moments of a
// session's life they are told of: each turn as it begins, the recall it waits for, the exchange it ends with and the recall readied for
// the next, what a compaction is about to fold away, the work of a subagent, the conversation compacted and closed
type Memory struct {
	Registry
	moments
	config   *config.Config
	sessions *sessions.Sessions
	skills   *skills.Skills
	mu       sync.Mutex
	// Services open, by profile
	open map[string]opened
	// Closed for good: no service opens again and no work starts
	closed bool
}

type opened struct {
	name    string
	service Service
}

// Memory over the sessions it reads conversations from and the skills its journey reads
func New(cfg *config.Config, stores *sessions.Sessions, skillset *skills.Skills) *Memory {
	m := &Memory{config: cfg, sessions: stores, skills: skillset, open: map[string]opened{}}
	m.recalls, m.calls, m.workers, m.asked = newGate(), newGate(), map[string]*worker{}, map[string]Ask{}
	m.Registry.host = m
	memoryconfig.Register(cfg, m.options)
	return m
}

// Adds a registrant; a registry nested in the host reaches it through Host
func (m *Memory) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = m
	}
	m.Registry.Register(registrant)
}

// Services the profile of the settings may pick, those its extensions bring among them
func (m *Memory) options(values *config.Config) []config.Option {
	var options []config.Option
	for _, kind := range m.Of(values) {
		options = append(options, config.Option{Value: kind.Name, Title: kind.Title, About: kind.About})
	}
	return options
}

// Settings of the profile the settings are of, as the profile keeps them, without the values a session sets over them
func (m *Memory) Own(cfg *config.Config) *config.Config {
	return m.config.In(cfg.Profile())
}

// Kind of service the profile uses, read from its own settings; false when it uses none, names one not registered or one that lacks what
// it needs
func (m *Memory) Uses(cfg *config.Config) (Kind, bool) {
	own := m.Own(cfg)
	kind, ok := m.KindOf(own, own.GetString(memoryconfig.Service))
	if !ok || kind.Lacks != nil && kind.Lacks(own) != "" {
		return Kind{}, false
	}
	return kind, true
}

// The outside service the profile uses, opened from the profile's own settings the first time it is asked for; false when it uses none,
// the one it names can't run, or memory is closed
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
		// The service let go closes after what was queued for it, in order
		if !m.later(cfg, writeTask, func(context.Context) { closeQuietly(current) }) {
			go closeQuietly(current)
		}
	}
	if !uses {
		return nil, false
	}
	service, err := kind.Open(m.Own(cfg))
	if err != nil {
		log.Warn().Str("service", kind.Name).Str("profile", profile).Err(err).Msg("memory service did not open")
		return nil, false
	}
	m.open[profile] = opened{name: kind.Name, service: service}
	return service, true
}

func closeQuietly(o opened) {
	if err := o.service.Close(); err != nil {
		log.Debug().Str("service", o.name).Err(err).Msg("memory service did not close")
	}
}

// The conversation of the session as exchanges of what the user sent and what the agent answered last, read from the store the settings of
// its profile name; a session of another profile is not there, so no profile's service ever hears another's conversation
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

// Exchanges of the messages: each message of the user with the last text the agent answered it with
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

// Tells the outside service of the profile of a change to the notes, in the background: each op with the whole entry it made, or the one it
// removed. The ops are pinned to the entries they picked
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

// Whether the outside service the profile uses saves a checkpoint of a session before it is compacted, read without opening it
func (m *Memory) Checkpoints(cfg *config.Config) bool {
	kind, ok := m.Uses(cfg)
	return ok && kind.Checkpoints
}

// Closes every outside service open once the work queued for them ran, in order, for five seconds at most, then letting go of the rest; no
// service opens again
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
