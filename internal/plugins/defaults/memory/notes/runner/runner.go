// Reviews of a session for what to keep: each one a run of the runner host in a session that starts from the session reviewed,
// with only the memory and skill tools, file reading and search and the tools the profile adds, which tells the session what it saved once
// it ended
package runner

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/memory"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
	"github.com/nickheyer/icebath/v2/internal/skills"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Source of the runs that review a session, whose turns memory never keeps
const Source = "memory_review"

// Most model calls of a review
const steps = 16

// Times a review that a turn came before is queued again before it is dropped
const requeues = 3

// Longest a turn that came before reviews waits for them to stop before it goes on
const preemptWait = 2 * time.Second

// Name of the memory tool, whose writes start the turns toward a memory review again
const memoryTool = "memory"

// Input tokens a whole review may send when the profile names no budget: a share of the model's window, at most the cap, and the budget
// when the window is not known
const (
	windowShare = 0.75
	budgetCap   = 600_000
	budgetUnset = 120_000
)

// Dollars below which a difference of costs is the rounding of their sums
const negligible = 1e-9

// Tools every review may call besides the skill tools: reading files and searching them
var reading = []string{"read_file", "search_files"}

// What a review looks at
type Scope int

const (
	Memory Scope = iota
	Skills
	Both
)

// A review going on, as the memory tool sees it
type Review struct {
	// Session it reviews, which its writes are for
	Session string
	// The user asked for it, so what it deletes is not held for approval
	Attended bool
}

// A review the host follows: the profile it is of, what it looks at, the run it goes on in once it started, what stops its wait for a
// quiet session, and what closes once its run ended
type review struct {
	Review
	profile string
	scope   Scope
	focus   string
	run     *runner.Run
	cancel  context.CancelFunc
	done    chan struct{}
	// Where the requests of its run go, and whether a model server of this machine or its network serves them, once its run started
	endpoint provider.Identity
	local    bool
	// Session whose turn stopped its run, empty while none did
	preempted string
	// Times a turn that came before had it queued again, and the session of the last such turn, which it waits to be quiet too
	attempts int
	after    string
}

// Closes what says the review's run ended, once, r.mu held
func (h *review) end() {
	select {
	case <-h.done:
	default:
		close(h.done)
	}
}

// Sessions the review waits to be quiet before its run starts: the one whose turn stopped it before, then its own
func (h *review) waits() []string {
	if h.after == "" || h.after == h.Session {
		return []string{h.Session}
	}
	return []string{h.after, h.Session}
}

// Context the run of the review goes on in: a review whose skill changes the agent makes, one the user attends when they asked for it,
// where every guard of a review holds and only the gates for reviews nobody asked for stand down
func (h *review) scoped(ctx context.Context) context.Context {
	ctx = skills.As(skills.Review(ctx), skills.ActorAgent)
	if h.Attended {
		ctx = skills.Attended(ctx)
	}
	return ctx
}

// Counts of a session toward its reviews: turns since the memory tool last wrote, tool-calling model steps since skill_manage last did, the
// tool-calling steps of the turn running, which its end counts, and whether the turn running wrote memory
type count struct {
	turns, iterations, steps int
	wrote                    bool
}

// What a turn of the session that ended is due for, as its end decided it: a review of memory, of the skills, and whether a due review runs
// in the background for the session
type verdict struct {
	memory, skills, background bool
}

// The reviews of every session, each run through the runner host on the model the review task is held to
type Reviews struct {
	registry  *runner.Registry
	tools     *tools.Registry
	sessions  *sessions.Registry
	providers *provider.Registry
	models    *models.Registry
	mu        sync.Mutex
	counts    map[string]*count
	// What the end of each session's last turn decided, until the turn's end acts on it
	decided map[string]verdict
	// Session a compaction continued each session in, whose counts go on there
	continued map[string]string
	// Reviews going on, by the session they review
	running map[string]*review
}

func Register(registry *runner.Registry, toolset *tools.Registry, stores *sessions.Registry, providers *provider.Registry,
	catalog *models.Registry) *Reviews {
	r := &Reviews{registry: registry, tools: toolset, sessions: stores, providers: providers, models: catalog, counts: map[string]*count{},
		decided: map[string]verdict{}, continued: map[string]string{}, running: map[string]*review{}}
	registry.Register(r)
	stores.OnRelease(r.release)
	return r
}

func (*Reviews) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "Memory review"}}
}

// Key of a setting of the review task
func taskKey(name string) string { return auxiliary.Task{Name: memoryconfig.ReviewTask}.Key(name) }

// Starts again what the reviews of the session wait for once a call wrote what they would: the memory tool the turns toward a memory
// review, from the end of its turn, and skill_manage the tool-calling model steps toward a review of the skills, at once
func (r *Reviews) Called(session, tool string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch tool {
	case memoryTool:
		r.count(session).wrote = true
	case skills.ManageTool:
		c := r.count(session)
		c.iterations, c.steps = 0, 0
	}
}

// Counts a model step of the session that made tool calls, which the end of its turn counts toward a review of the skills
func (r *Reviews) Iterated(session string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.count(session).steps++
}

// Counts of the session, those of the session a compaction continued it in, r.mu held
func (r *Reviews) count(session string) *count {
	session = r.key(session)
	c := r.counts[session]
	if c == nil {
		c = &count{}
		r.counts[session] = c
	}
	return c
}

// Session the counts of the session are kept under: the last a compaction continued it in, r.mu held
func (r *Reviews) key(session string) string {
	for next, ok := r.continued[session]; ok; next, ok = r.continued[session] {
		session = next
	}
	return session
}

// Carries the counts of a session over to the session a compaction continued it in, so the turns and steps before it count toward the
// reviews of the conversation as it goes on there
func (r *Reviews) Continued(from, to string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, already := r.continued[from]; already || from == to || r.key(to) == from {
		return
	}
	old, counted := r.counts[from]
	due, decided := r.decided[from]
	delete(r.counts, from)
	delete(r.decided, from)
	r.continued[from] = to
	if counted {
		c := r.count(to)
		c.turns, c.iterations, c.steps, c.wrote = c.turns+old.turns, c.iterations+old.iterations, c.steps+old.steps, c.wrote || old.wrote
	}
	if _, has := r.decided[r.key(to)]; decided && !has {
		r.decided[r.key(to)] = due
	}
}

// Lets go of the counts of a session closed or deleted, and of the sessions continued in it. Those of a session a compaction continued
// elsewhere live on there, and the turn of the session still ending counts there
func (r *Reviews) release(_ context.Context, session string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, continued := r.continued[session]; continued {
		return
	}
	delete(r.counts, session)
	delete(r.decided, session)
	var gone []string
	for from := range r.continued {
		if r.key(from) == session {
			gone = append(gone, from)
		}
	}
	for _, from := range gone {
		delete(r.continued, from)
	}
}

// Whether the session is one a person's turns go on in, which memory keeps and reviews: not a subagent's, nor one a run of a feature made,
// such as a review or a scheduled job. A session that can't be looked up is not
func (r *Reviews) Personal(ctx context.Context, cfg *config.Config, session string) bool {
	record, err := r.record(ctx, cfg, session)
	return err == nil && !r.fed(record.GetSource())
}

// Whether sessions of the source are a subagent's or a run's of a feature
func (r *Reviews) fed(source string) bool {
	return source == sessions.SourceSubagent ||
		slices.ContainsFunc(r.registry.Host().Sources(), func(s runner.Source) bool { return s.Name == source })
}

func (r *Reviews) record(ctx context.Context, cfg *config.Config, session string) (*sessionsv1.Session, error) {
	store, err := r.store(cfg)
	if err != nil {
		return nil, err
	}
	return store.Get(ctx, session)
}

// The review signals the turn of the session that ended gives, decided once for the turn and kept for its end (Tick): the turn counted,
// each review due as the profile's intervals say for the tools the turn offered, and whether a due review runs in the background for a
// session of the source
func (r *Reviews) Review(cfg *config.Config, session, source string, offered []string) hooks.ReviewSignals {
	background := cfg.GetBool(taskKey(memoryconfig.ReviewEnabled)) && !r.fed(source) &&
		r.Personal(r.registry.Host().Context(), cfg, session)
	return r.decide(cfg, session, offered, background)
}

// Counts the turn of the session that ended and decides the reviews it is due for, kept for the turn's end. With the memory tool and a
// store of it offered the turn counts toward a memory review, and a turn that wrote memory ends with none counted. With skill_manage
// offered the turn's tool-calling model steps count toward a review of the skills. A due review starts its count again; the signals give
// the steps counted before that
func (r *Reviews) decide(cfg *config.Config, session string, offered []string, background bool) hooks.ReviewSignals {
	memoryEvery, skillsEvery := cfg.GetInt(memoryconfig.NudgeInterval), cfg.GetInt(skillsconfig.CreationNudge)
	remembers := memoryEvery > 0 && slices.Contains(offered, memoryTool) && len(memory.StoreOf(cfg).On()) > 0
	learns := skillsEvery > 0 && slices.Contains(offered, skills.ManageTool)
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.count(session)
	due := verdict{background: background}
	if remembers {
		if c.turns++; c.turns >= memoryEvery {
			due.memory, c.turns = true, 0
		}
	}
	if c.wrote {
		c.turns, c.wrote = 0, false
	}
	if learns {
		c.iterations += c.steps
	}
	c.steps = 0
	iterations := c.iterations
	if learns && c.iterations >= skillsEvery {
		due.skills, c.iterations = true, 0
	}
	r.decided[r.key(session)] = due
	return hooks.ReviewSignals{SkillIterations: iterations, MemoryTurns: c.turns, SkillDue: due.skills, MemoryDue: due.memory,
		Background: background, SkillEvery: skillsEvery, MemoryEvery: memoryEvery}
}

// Takes what the end of the session's last turn decided, false when it decided nothing
func (r *Reviews) take(session string) (verdict, string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	session = r.key(session)
	due, ok := r.decided[session]
	delete(r.decided, session)
	return due, session, ok
}

// Ends the turn of the session for its reviews: the turn's end decided the reviews it is due for (Review), or for a turn the agent decided
// none for they are decided now, as the agent would on the tools the session's surface is offered. Those due start in the background when
// the turn answered, of the session the conversation goes on in
func (r *Reviews) Tick(ctx context.Context, cfg *config.Config, session string, answered bool) {
	due, current, decided := r.take(session)
	if !decided {
		source, personal := "", false
		if record, err := r.record(ctx, cfg, current); err == nil {
			source, personal = sessions.Surface(record), !r.fed(record.GetSource())
		}
		var offered []string
		for _, def := range r.tools.Offered(&tools.Env{Config: cfg, Platform: source}) {
			offered = append(offered, def.Name)
		}
		r.decide(cfg, current, offered, cfg.GetBool(taskKey(memoryconfig.ReviewEnabled)) && personal && !r.fed(source))
		due, current, _ = r.take(current)
	}
	if !answered || !due.background || !due.memory && !due.skills {
		return
	}
	scope := Both
	switch {
	case !due.skills:
		scope = Memory
	case !due.memory:
		scope = Skills
	}
	if _, err := r.Start(cfg, current, scope, "", false); err != nil {
		log.Debug().Str("session", current).Err(err).Msg("a review of the session did not start")
	}
}

// The review whose run goes on in the session, false for a session no review runs in
func (r *Reviews) Of(session string) (Review, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, review := range r.running {
		if review.run != nil && review.run.Current() == session {
			return review.Review, true
		}
	}
	return Review{}, false
}

// Starts a review of the session in the background, one at a time for a session. One the user did not ask for waits while
// the session replies, as the profile says. False when one runs already
func (r *Reviews) Start(cfg *config.Config, session string, scope Scope, focus string, attended bool) (bool, error) {
	host := r.registry.Host()
	if _, ok := host.Driver(); !ok {
		return false, runner.ErrNoDriver
	}
	r.mu.Lock()
	if _, busy := r.running[session]; busy {
		r.mu.Unlock()
		return false, nil
	}
	held := &review{Review: Review{Session: session, Attended: attended}, profile: cfg.Profile(), scope: scope, focus: focus,
		done: make(chan struct{})}
	r.running[session] = held
	r.mu.Unlock()
	r.launch(cfg, held)
	return true, nil
}

// Goes on with the review in the background: one the user did not ask for waits for quiet sessions, as the profile says, and starts only
// while the profile's reviews are still on, then its run starts
func (r *Reviews) launch(cfg *config.Config, held *review) {
	r.registry.Host().Go(held.profile, func(ctx context.Context) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		r.mu.Lock()
		held.cancel = cancel
		r.mu.Unlock()
		if !held.Attended {
			if !r.quiet(ctx, cfg, held) {
				r.forget(held)
				return
			}
			if !cfg.GetBool(taskKey(memoryconfig.ReviewEnabled)) {
				log.Info().Str("session", held.Session).Msg("A held review of the session was dropped, as reviews were turned off while it waited")
				r.forget(held)
				return
			}
		}
		if err := r.dispatch(ctx, cfg, held); err != nil {
			r.forget(held)
			log.Warn().Str("session", held.Session).Err(err).Msg("a review of the session did not start")
			if held.Attended {
				r.note(cfg, held.Session, "The review of this session did not start. "+strs.Sentence(err.Error()))
			}
		}
	})
}

// Stops each review of the profile that a turn starting in the session comes before: one the user did not ask for, held for quiet sessions
// as the profile says, whose run goes on on the model server of this machine or its network the session's own requests go to. Each is
// queued again (requeue), and the turn waits a short while for their runs to stop. The turns of a review stop none
func (r *Reviews) Preempt(ctx context.Context, cfg *config.Config, session string) {
	if cfg.GetString(taskKey(memoryconfig.ReviewDefer)) == memoryconfig.DeferNever {
		return
	}
	if _, reviewing := r.Of(session); reviewing {
		return
	}
	profile := cfg.Profile()
	r.mu.Lock()
	var local []*review
	for _, held := range r.running {
		if held.run != nil && held.local && !held.Attended && held.preempted == "" && held.profile == profile {
			local = append(local, held)
		}
	}
	r.mu.Unlock()
	if len(local) == 0 {
		return
	}
	record, err := r.record(ctx, cfg, session)
	if err != nil {
		return
	}
	// The session keeps its address as the settings wrote it, every ${NAME} kept, which is read for use as it is sent
	base, _ := cfg.Expanded(record.GetBaseUrl()).(string)
	address, _ := r.endpoint(cfg, record.GetProvider(), base)
	turn := identity(record.GetProvider(), address)
	var stopped []*review
	r.mu.Lock()
	for _, held := range local {
		if r.running[held.Session] == held && held.preempted == "" && provider.SameEndpoint(turn, held.endpoint) {
			held.preempted = session
			stopped = append(stopped, held)
		}
	}
	r.mu.Unlock()
	host := r.registry.Host()
	for _, held := range stopped {
		host.CancelOf(held.profile, Source, held.Session, "A turn on the same model server came first, so the review waits to run again.")
	}
	wait := time.NewTimer(preemptWait)
	defer wait.Stop()
	for _, held := range stopped {
		select {
		case <-held.done:
		case <-ctx.Done():
			return
		case <-wait.C:
			log.Warn().Str("session", session).Dur("waited", preemptWait).
				Msg("A background review did not stop in time for a turn that came first, so the turn goes on beside it")
			return
		}
	}
}

// Queues a review whose run a turn stopped again, to wait for quiet sessions and run as it would have, three times at most: past that it
// is dropped. A review of the session that started meanwhile stands in its place
func (r *Reviews) requeue(cfg *config.Config, held *review, after string) {
	if held.attempts >= requeues {
		log.Info().Str("session", held.Session).Msgf("Preempted background review dropped after %d requeues", requeues)
		return
	}
	again := &review{Review: held.Review, profile: held.profile, scope: held.scope, focus: held.focus, attempts: held.attempts + 1,
		after: after, done: make(chan struct{})}
	r.mu.Lock()
	if current, ok := r.running[held.Session]; ok && current != held {
		r.mu.Unlock()
		return
	}
	r.running[held.Session] = again
	r.mu.Unlock()
	log.Info().Str("session", held.Session).Int("attempt", again.attempts).Msg("A background review a turn came before waits to run again")
	r.launch(cfg, again)
}

// Address the requests of a route of the provider go to, the provider's own where the route names none, and whether a model server of this
// machine or its network serves them
func (r *Reviews) endpoint(cfg *config.Config, name, base string) (string, bool) {
	local := false
	if instance, ok := r.providers.Instance(cfg, name); ok {
		base, local = cmp.Or(base, instance.Spec.BaseURL), instance.Spec.Local
	}
	return base, local || models.Local(base)
}

// Backend the requests of the provider at the address reach, as two routes are told to share their address by
func identity(name, address string) provider.Identity {
	return provider.Identity{Provider: strings.ToLower(strings.TrimSpace(name)), Address: provider.RouteAddress(address)}
}

// Gives up the reviews of the profile still waiting for a quiet session before its folder moves or goes. Those running are runs, which the
// host stops itself
func (r *Reviews) Stop(profile string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, held := range r.running {
		if held.profile == profile && held.run == nil && held.cancel != nil {
			held.cancel()
		}
	}
	return nil
}

// Waits while the sessions the review waits for reply, when the profile says a review waits for that, at most as long as it says. Each
// reply running is waited for once, to its end; where nothing tells when a session goes quiet only the limit ends the wait. false when
// icebath stops first
func (r *Reviews) quiet(ctx context.Context, cfg *config.Config, held *review) bool {
	if cfg.GetString(taskKey(memoryconfig.ReviewDefer)) == memoryconfig.DeferNever {
		return true
	}
	host := r.registry.Host()
	deadline := time.NewTimer(cfg.GetDuration(taskKey(memoryconfig.ReviewDeferAge)))
	defer deadline.Stop()
	for _, session := range held.waits() {
		select {
		case <-ctx.Done():
			return false
		case <-deadline.C:
			return true
		case <-host.Quiet(session):
		}
	}
	return true
}

func (r *Reviews) store(cfg *config.Config) (sessions.Store, error) {
	return r.sessions.Of(cfg)
}

// Starts the run of the review: a session made from the session reviewed, which no list of sessions shows, as much of it carried over
// as the budget allows, on the model the review task is held to, with every tool off but those the review may call. The skill tools hold
// its writes to the guards of a review
func (r *Reviews) dispatch(ctx context.Context, cfg *config.Config, held *review) error {
	record, err := r.record(ctx, cfg, held.Session)
	if err != nil {
		return err
	}
	route, effort, speed := r.route(cfg, record)
	budget := r.budget(ctx, cfg, route)
	address, local := r.endpoint(cfg, route.Provider, route.BaseURL)
	text, allowed := held.scope.prompt(cfg, held.focus)
	// Each reply the review's session stores is what wakes the look at what it sent
	replied := make(chan struct{}, 1)
	request := runner.Request{Profile: cfg.Profile(), Source: Source, Origin: held.Session, Title: "Memory review", From: held.Session,
		// As many characters of the session as the budget has tokens, about a quarter of it, leaving room for the review's own calls
		FromLimit: budget, Text: text, Display: "Reviewing the session for what to keep", Provider: route.Provider, Model: route.Model,
		Effort: effort, Speed: speed, Settings: map[string]any{toolsconfig.Disabled: r.disabled(cfg, allowed)}, Unattended: true, Hidden: true,
		Steps: steps, Scope: held.scoped, Watch: func(step runner.Step) {
			if step.Message.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
				select {
				case replied <- struct{}{}:
				default:
				}
			}
		}}
	host := r.registry.Host()
	// The lock is held until the run is known, so the memory tool asking whose run a session is waits for it
	r.mu.Lock()
	defer r.mu.Unlock()
	run, err := host.Dispatch(ctx, request, func(run *runner.Run) { r.ended(cfg, held, run) })
	if err != nil {
		return err
	}
	held.run, held.endpoint, held.local = run, identity(route.Provider, address), local
	host.Go(cfg.Profile(), func(ctx context.Context) { r.watch(ctx, cfg, held, budget, replied) })
	return nil
}

// Provider, model and effort of a review: those the review task is held to, otherwise the reviewed session's own. And the speed of the
// review task, normal where it names none. A provider the task names that the profile no longer has gives way to the session's, with the
// model chosen for it
func (r *Reviews) route(cfg *config.Config, session *sessionsv1.Session) (provider.Route, string, string) {
	held := auxiliary.Held(cfg, r.providers, memoryconfig.ReviewTask)
	if held.Missing != "" {
		log.Warn().Str("provider", held.Missing).
			Msg("The memory review names a provider this profile no longer has, so it runs on the session's own model")
	}
	if held.Provider == "" || held.Provider == session.GetProvider() {
		// The session keeps its address as the settings wrote it, every ${NAME} kept, which is read for use as it is sent
		recorded := session.GetBaseUrl()
		base, _ := cfg.Expanded(recorded).(string)
		return provider.Route{Provider: session.GetProvider(), Model: cmp.Or(held.Model, session.GetModel()), BaseURL: base,
			Address: provider.Written{As: recorded, Read: base}}, held.Effort, held.Speed
	}
	return provider.Route{Provider: held.Provider, Model: held.Model}, held.Effort, held.Speed
}

// Most input tokens the whole review may send: the profile's budget, otherwise a share of the model's window
func (r *Reviews) budget(ctx context.Context, cfg *config.Config, route provider.Route) int {
	if budget := cfg.GetInt(taskKey(memoryconfig.ReviewBudget)); budget > 0 {
		return budget
	}
	if catalog := r.models.Host(); catalog != nil && route.Model != "" {
		if window := catalog.ContextLength(ctx, cfg, route); window > 0 {
			return min(budgetCap, max(1, int(float64(window)*windowShare)))
		}
	}
	return budgetUnset
}

// Tools turned off for the review: those the profile turns off, and every tool it may not call
func (r *Reviews) disabled(cfg *config.Config, allowed []string) []string {
	disabled := cfg.GetStringSlice(toolsconfig.Disabled)
	for _, def := range r.tools.Tools() {
		if !slices.Contains(allowed, def.Name) && !slices.Contains(disabled, def.Name) {
			disabled = append(disabled, def.Name)
		}
	}
	return disabled
}

// Looks at what the review's session sent each time it stored a reply, until the review ended, stopping it once that passes the budget
func (r *Reviews) watch(ctx context.Context, cfg *config.Config, held *review, budget int, replied <-chan struct{}) {
	host := r.registry.Host()
	store, err := r.store(cfg)
	if err != nil {
		return
	}
	for {
		select {
		case <-held.done:
			return
		case <-ctx.Done():
			return
		case <-replied:
		}
		id := held.run.Current()
		if id == "" {
			continue
		}
		session, err := store.Get(ctx, id)
		if err != nil {
			continue
		}
		usage := session.GetUsage()
		if sent := usage.GetInput() + usage.GetCacheRead() + usage.GetCacheWrite(); sent > int64(budget) {
			host.CancelOf(cfg.Profile(), Source, held.Session, "The review stopped once it had sent as much as its budget allows.")
			return
		}
	}
}

// Tells the session what the review saved, counts what it spent to the session reviewed, and deletes the review's own session. A review
// whose run a turn that came before stopped is queued again instead
func (r *Reviews) ended(cfg *config.Config, held *review, run *runner.Run) {
	defer r.forget(held)
	r.mu.Lock()
	held.end()
	preempted := held.preempted
	r.mu.Unlock()
	ctx := context.WithoutCancel(r.registry.Host().Context())
	session := cmp.Or(run.Reply.Session, run.Current())
	var messages []*sessionsv1.Message
	if store, err := r.store(cfg); err == nil && session != "" {
		if all, err := store.Messages(ctx, session, sessions.Model); err == nil {
			messages = own(all)
		}
		spent(ctx, store, held.profile, session, held.Session)
		if _, err := store.Delete(ctx, session); err != nil {
			log.Debug().Str("session", session).Err(err).Msg("the session of a review was not deleted")
		}
	}
	if preempted != "" && run.Reply.Halt == runner.HaltAsked {
		r.requeue(cfg, held, preempted)
		return
	}
	mode := cfg.GetString(memoryconfig.Notices)
	note := ""
	switch failure := run.Reply.Failure; {
	case failure != "":
		log.Warn().Str("session", held.Session).Str("error", failure).Msg("a review of the session did not finish")
		if held.Attended {
			note = "The review of this session did not finish. " + strs.Sentence(failure)
		}
	case mode == memoryconfig.NoticesOff && !held.Attended:
	default:
		note = SavedNote(Saved(messages, mode), mode == memoryconfig.NoticesVerbose)
		if note == "" && held.Attended {
			note = "The review of this session found nothing to save."
		}
	}
	if note != "" {
		r.note(cfg, held.Session, note)
	}
}

// Adds the note to the session's transcript once its reply running is over, in the background
func (r *Reviews) note(cfg *config.Config, session, text string) {
	host := r.registry.Host()
	host.Go(cfg.Profile(), func(ctx context.Context) {
		if err := host.Note(ctx, session, text); err != nil && !errors.Is(err, context.Canceled) {
			log.Debug().Str("session", session).Err(err).Msg("the session was not told what the review saved")
		}
	})
}

// Drops the review from those going on and says it ended
func (r *Reviews) forget(held *review) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running[held.Session] == held {
		delete(r.running, held.Session)
	}
	held.end()
}

// Messages the review wrote: those after the last message of the user, which is the review's own prompt
func own(messages []*sessionsv1.Message) []*sessionsv1.Message {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].GetRole() == sessionsv1.Role_ROLE_USER {
			return messages[i+1:]
		}
	}
	return nil
}

// Counts what the review's session spent to the session reviewed, under the review task and kept off that session's own counters, before
// the review's session is deleted
func spent(ctx context.Context, store sessions.Store, profile, fork, reviewed string) {
	// Get reads the session once the usage writer applied every call queued before it, so the counters and the rows below hold them all
	session, err := store.Get(ctx, fork)
	if err != nil {
		return
	}
	rows, err := store.Usages(ctx, []string{fork})
	if err != nil {
		log.Debug().Str("session", reviewed).Err(err).Msg("a review was not counted to its session")
		return
	}
	for _, call := range carried(session, rows, profile) {
		if err := store.AuxiliaryUsage(ctx, reviewed, memoryconfig.ReviewTask, call); err != nil {
			log.Debug().Str("session", reviewed).Err(err).Msg("a review was not counted to its session")
			return
		}
	}
}

// carried returns the helper calls that put what the review's session spent on the session reviewed, profile being the profile a missing
// session row is made under. Each usage row of the review's session goes over on the route that served its calls: its own turns', and its
// helper models', which its own counters leave out. What its counters hold beyond the rows they count goes over on its own model and
// route, priced as its counters say. Nil when it spent nothing
func carried(session *sessionsv1.Session, rows []insights.Row, profile string) []sessions.AuxiliaryCall {
	var out []sessions.AuxiliaryCall
	// What the rows the review's own counters count add up to
	var counted insights.Usage
	for _, row := range rows {
		if ownRow(row) {
			counted = sum(counted, row.Usage)
		}
		out = append(out, carry(row, profile)...)
	}
	usage := session.GetUsage()
	rest := sessions.AuxiliaryCall{Model: session.GetModel(), Provider: session.GetProvider(), BaseURL: session.GetBaseUrl(),
		Tokens: sessions.TokenCounts{Input: max(usage.GetInput()-counted.Input, 0), Output: max(usage.GetOutput()-counted.Output, 0),
			CacheRead: max(usage.GetCacheRead()-counted.CacheRead, 0), CacheWrite: max(usage.GetCacheWrite()-counted.CacheWrite, 0),
			Reasoning: max(usage.GetReasoning()-counted.Reasoning, 0)},
		Calls: max(usage.GetApiCalls()-counted.Calls, 0), Estimated: beyond(usage.GetEstimatedCost(), counted.Cost),
		Actual: beyond(usage.GetActualCost(), counted.Actual), CostStatus: usage.GetCostStatus(), CostSource: usage.GetCostSource(),
		Profile: profile}
	if rest.Calls > 0 || rest.Tokens.Any() || rest.Estimated != 0 || rest.Actual != 0 {
		out = append(out, rest)
	}
	return out
}

// ownRow reports whether a session's own counters count the calls of its usage row: its own turns, the turns a route of the turn such as
// the voice mode model ran, and a row with no call and no token, which carries what other sessions cost it, such as its subagents. Every
// other row is a helper model's, whose calls the counters leave out
func ownRow(row insights.Row) bool {
	return row.Task == "" || row.Task == speechconfig.VoiceChat || row.Calls == 0 && row.Tokens() == 0 && row.Reasoning == 0
}

// carry returns the helper calls that put one usage row of the review's session on the session reviewed, on the route that served the
// row's calls. The calls whose cost was unknown and those a subscription covered go as calls of their own, without tokens, so both counts
// stay as the row keeps them, and the rest go with every token and cost of the row as calls priced by an estimate. A row with tokens but no
// call keeps them under the one status it counted them by
func carry(row insights.Row, profile string) []sessions.AuxiliaryCall {
	route := sessions.AuxiliaryCall{Model: row.Model, Provider: row.Provider, BaseURL: row.BaseURL, Profile: profile}
	unpriced := min(row.Unpriced, row.Calls)
	included := min(row.Included, row.Calls-unpriced)
	var out []sessions.AuxiliaryCall
	for _, part := range []struct {
		calls  int64
		status string
	}{{unpriced, insights.Unpriced}, {included, insights.Included}} {
		if part.calls > 0 {
			split := route
			split.Calls, split.CostStatus = part.calls, part.status
			out = append(out, split)
		}
	}
	whole := route
	whole.Tokens = sessions.TokenCounts{Input: row.Input, Output: row.Output, CacheRead: row.CacheRead, CacheWrite: row.CacheWrite,
		Reasoning: row.Reasoning}
	whole.Calls, whole.Estimated, whole.Actual = row.Calls-unpriced-included, row.Cost, row.Actual
	switch {
	case whole.Calls > 0:
		whole.CostStatus = insights.Estimated
	case row.Calls > 0:
		// Every call went over above, so the tokens go with no status, which counts no call of theirs
	case row.Unpriced > 0:
		whole.CostStatus = insights.Unpriced
	case row.Included > 0:
		whole.CostStatus = insights.Included
	}
	if whole.Calls > 0 || whole.Tokens.Any() || whole.Estimated != 0 || whole.Actual != 0 {
		out = append(out, whole)
	}
	return out
}

// sum returns both usages added counter by counter
func sum(a, b insights.Usage) insights.Usage {
	return insights.Usage{Calls: a.Calls + b.Calls, Input: a.Input + b.Input, Output: a.Output + b.Output, CacheRead: a.CacheRead + b.CacheRead,
		CacheWrite: a.CacheWrite + b.CacheWrite, Reasoning: a.Reasoning + b.Reasoning, Cost: a.Cost + b.Cost, Actual: a.Actual + b.Actual,
		Unpriced: a.Unpriced + b.Unpriced, Included: a.Included + b.Included}
}

// beyond returns the dollars a counter holds beyond what its rows add up to, none for less than the rounding of their sum
func beyond(total, rows float64) float64 {
	if rest := total - rows; rest > negligible {
		return rest
	}
	return 0
}
