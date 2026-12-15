// Package runner executes background and user-initiated memory and skill reviews.
package runner

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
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
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Source is the runner source name for memory review runs.
const Source = "memory_review"

// Maximum model steps per review run.
const steps = 16

// Maximum times a preempted review is requeued before being dropped.
const requeues = 3

// Maximum time a user turn waits for preempted reviews to stop, and profile stop wait bound.
const (
	preemptWait   = 2 * time.Second
	stopWait      = 10 * time.Second
	preemptReason = "Preempted by a new turn on the same model server, waiting to retry."
)

// Built-in memory tool name; writes reset the memory review turn counter.
const memoryTool = "memory"

// Default token budgets when no profile budget is configured (75% of model window, capped at budgetCap).
const (
	windowShare = 0.75
	budgetCap   = 600_000
	budgetUnset = 120_000
)

// Cost delta threshold below which differences are treated as floating-point rounding.
const negligible = 1e-9

// Read-only tools always allowed during a review.
var reading = []string{"read_file", "search_files"}

// Scope selects what a review inspects.
type Scope int

const (
	Memory Scope = iota
	Skills
	Both
)

// Review describes an active review session.
type Review struct {
	// Session being reviewed, which receives the review's memory writes.
	Session string
	// Attended is true for user-triggered reviews, allowing direct deletions without staging.
	Attended bool
}

// review tracks an active or queued review job.
type review struct {
	Review
	profile     string
	origin      string
	scope       Scope
	focus       string
	run         *runner.Run
	dispatching bool
	cancel      context.CancelFunc
	done        chan struct{}
	// Request endpoint and local-server flag once the route is resolved.
	endpoint provider.Identity
	local    bool
	// Session ID of the turn that preempted this run, if any.
	preempted string
	// Requeue count and the preempting session ID to wait on before restarting.
	attempts int
	after    string
}

// end closes h.done once. Caller must hold r.mu.
func (h *review) end() {
	select {
	case <-h.done:
	default:
		close(h.done)
	}
}

// over reports whether the review has ended. Caller must hold r.mu.
func (h *review) over() bool {
	select {
	case <-h.done:
		return true
	default:
		return false
	}
}

// preemptible reports whether a turn of profile on the review's endpoint preempts it: an unattended review of profile running or
// dispatching on a local server that no other turn preempted yet. Caller must hold r.mu.
func (h *review) preemptible(profile string) bool {
	return (h.run != nil || h.dispatching) && h.local && !h.Attended && h.preempted == "" && h.profile == profile && !h.over()
}

// waits returns the sessions that must go idle before this review starts.
func (h *review) waits() []string {
	if h.after == "" || h.after == h.Session {
		return []string{h.Session}
	}
	return []string{h.after, h.Session}
}

// scoped marks ctx as an agent-triggered skill review, and attended when user-initiated.
func (h *review) scoped(ctx context.Context) context.Context {
	ctx = skills.As(skills.Review(ctx), skills.ActorAgent)
	if h.Attended {
		ctx = skills.Attended(ctx)
	}
	return ctx
}

// count tracks turns and tool-calling steps since the last memory or skill update.
type count struct {
	turns, iterations, steps int
	wrote                    bool
}

// verdict records which reviews are due at the end of a turn.
type verdict struct {
	memory, skills, background bool
}

// Reviews coordinates periodic and on-demand session reviews.
type Reviews struct {
	registry  *runner.Registry
	tools     *tools.Registry
	sessions  *sessions.Registry
	providers *provider.Registry
	models    *models.Registry
	mu        sync.Mutex
	counts    map[string]*count
	// Verdict cached at turn end until Tick acts on it.
	decided map[string]verdict
	// Maps compacted session IDs to their successor sessions.
	continued map[string]string
	// Active or queued reviews keyed by reviewed session ID.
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

// taskKey returns the config key for a review task setting.
func taskKey(name string) string { return auxiliary.Task{Name: memoryconfig.ReviewTask}.Key(name) }

// Called records a memory or skill_manage call to reset the corresponding review counter.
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

// Iterated records a tool-calling model step toward the next skill review.
func (r *Reviews) Iterated(session string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.count(session).steps++
}

// count returns the counter for session, following compaction chains. Caller must hold r.mu.
func (r *Reviews) count(session string) *count {
	session = r.key(session)
	c := r.counts[session]
	if c == nil {
		c = &count{}
		r.counts[session] = c
	}
	return c
}

// key resolves the latest session ID in a compaction chain. Caller must hold r.mu.
func (r *Reviews) key(session string) string {
	for next, ok := r.continued[session]; ok; next, ok = r.continued[session] {
		session = next
	}
	return session
}

// Continued transfers review counters and active review tracking from a compacted session to its replacement.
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
	tip := r.key(to)
	if counted {
		c := r.count(tip)
		c.turns, c.iterations, c.steps, c.wrote = c.turns+old.turns, c.iterations+old.iterations, c.steps+old.steps, c.wrote || old.wrote
	}
	if _, has := r.decided[tip]; decided && !has {
		r.decided[tip] = due
	}
	if held, running := r.running[from]; running {
		delete(r.running, from)
		held.Session = tip
		if _, busy := r.running[tip]; !busy {
			r.running[tip] = held
		}
	}
}

// release clears counters, decisions, and continuation links for a closed session unless compacted. Active reviews keep running
// because sessions release when windows close or chats idle, and reviewing the final turn is still valuable. Session deletion
// stops active reviews via Deleted.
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

// Deleted stops the queued or running review of each session in ids, which were deleted for good: there is nothing left to review, and
// what the review would save belongs to a session that is gone.
func (r *Reviews) Deleted(ids []string) {
	type stopped struct {
		cancel          context.CancelFunc
		profile, origin string
		ran             bool
	}
	var stops []stopped
	seen := map[*review]bool{}
	r.mu.Lock()
	for _, id := range ids {
		for _, key := range []string{id, r.key(id)} {
			held := r.running[key]
			if held == nil || seen[held] {
				continue
			}
			seen[held] = true
			stops = append(stops, stopped{cancel: held.cancel, profile: held.profile, origin: cmp.Or(held.origin, held.Session),
				ran: held.run != nil})
		}
	}
	r.mu.Unlock()
	for _, stop := range stops {
		if stop.cancel != nil {
			stop.cancel()
		}
		if stop.ran {
			r.registry.Host().CancelOf(stop.profile, Source, stop.origin, "The reviewed session was deleted, so the review was stopped.")
		}
	}
}

// Personal reports whether session belongs to a direct user conversation rather than a subagent or runner.
func (r *Reviews) Personal(ctx context.Context, cfg *config.Config, session string) bool {
	record, err := r.record(ctx, cfg, session)
	return err == nil && !r.fed(record.GetSource())
}

// fed reports whether source is a subagent or a registered runner source.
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

// Review computes and records which reviews are due at the end of a turn.
func (r *Reviews) Review(cfg *config.Config, session, source string, offered []string) hooks.ReviewSignals {
	background := cfg.GetBool(taskKey(memoryconfig.ReviewEnabled)) && !r.fed(source) &&
		r.Personal(r.registry.Host().Context(), cfg, session)
	return r.decide(cfg, session, offered, background)
}

// decide updates review counters and returns the resulting review signals.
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

// take pops the cached verdict for session, if present.
func (r *Reviews) take(session string) (verdict, string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	session = r.key(session)
	due, ok := r.decided[session]
	delete(r.decided, session)
	return due, session, ok
}

// Tick evaluates due reviews at turn end and starts background reviews when appropriate.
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
	// A review session an earlier review could not settle is settled once the profile is in use again, off this turn's path.
	if fsx.IsFile(pendingPath(cfg)) {
		r.registry.Host().Go(cfg.Profile(), func(ctx context.Context) { r.settle(context.WithoutCancel(ctx), cfg) })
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
		log.Debug().Str("session", current).Err(err).Msg("failed to start session review")
	}
}

// Reviews.Of returns the active review running in the given runner session, if any.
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

// Start queues a review for session unless one is already running.
func (r *Reviews) Start(cfg *config.Config, session string, scope Scope, focus string, attended bool) (bool, error) {
	host := r.registry.Host()
	if _, ok := host.Driver(); !ok {
		return false, runner.ErrNoDriver
	}
	r.mu.Lock()
	session = r.key(session)
	if _, busy := r.running[session]; busy {
		r.mu.Unlock()
		return false, nil
	}
	ctx, cancel := context.WithCancel(host.Context())
	held := &review{Review: Review{Session: session, Attended: attended}, profile: cfg.Profile(), scope: scope, focus: focus,
		cancel: cancel, done: make(chan struct{})}
	r.running[session] = held
	r.mu.Unlock()
	r.launch(ctx, cfg, held)
	return true, nil
}

// launch waits for idle sessions (for unattended reviews) and dispatches the review run.
func (r *Reviews) launch(ctx context.Context, cfg *config.Config, held *review) {
	r.registry.Host().Go(held.profile, func(context.Context) {
		defer held.cancel()
		// Settle any leftover review session spend or deletion before starting a new review.
		r.settle(context.WithoutCancel(ctx), cfg)
		if !held.Attended {
			if !r.quiet(ctx, cfg, held) {
				r.forget(held)
				return
			}
			if !cfg.GetBool(taskKey(memoryconfig.ReviewEnabled)) {
				log.Info().Str("session", held.Session).Msg("Dropped deferred review because reviews were disabled while waiting")
				r.forget(held)
				return
			}
		}
		if err := r.dispatch(ctx, cfg, held); err != nil {
			r.forget(held)
			if errors.Is(err, context.Canceled) {
				return
			}
			log.Warn().Str("session", held.Session).Err(err).Msg("failed to start session review")
			if held.Attended {
				r.note(cfg, held.Session, "Failed to start the session review: "+strs.Sentence(err.Error()))
			}
		}
	})
}

// Preempt cancels unattended local reviews on the same endpoint when a turn of session arrives and requeues them. A turn no person
// asked for, such as one a message an integration injected started, first lets the review of its own session finish, until the turn's
// background wait ends (hooks.BackgroundWait); it preempts that review only if it still runs then. Reviews of other sessions on the
// endpoint are preempted at once.
func (r *Reviews) Preempt(ctx context.Context, cfg *config.Config, session string) {
	if cfg.GetString(taskKey(memoryconfig.ReviewDefer)) == memoryconfig.DeferNever {
		return
	}
	if _, reviewing := r.Of(session); reviewing {
		return
	}
	profile := cfg.Profile()
	if !r.contended(profile) {
		return
	}
	record, err := r.record(ctx, cfg, session)
	if err != nil {
		return
	}
	// Expand any ${VAR} placeholders in the recorded base URL.
	base, _ := cfg.Expanded(record.GetBaseUrl()).(string)
	address, _ := r.endpoint(cfg, record.GetProvider(), base)
	turn := identity(record.GetProvider(), address)
	ends, waits := hooks.BackgroundWait(ctx)
	stopped, spared := r.preempting(profile, session, turn, waits)
	r.halt(stopped)
	if len(spared) > 0 {
		if !r.spare(ctx, session, spared, ends) {
			return
		}
		// The second pass preempts the spared reviews still running, skipping those that finished during the wait, and any review that
		// started on the endpoint meanwhile.
		late, _ := r.preempting(profile, session, turn, false)
		r.halt(late)
		stopped = append(stopped, late...)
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
				Msg("Background review did not stop before preemptWait; continuing with the turn")
			return
		}
	}
}

// contended reports whether a turn of profile may preempt a review: an unattended review of profile runs on a local server.
func (r *Reviews) contended(profile string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, held := range r.running {
		if held.preemptible(profile) {
			return true
		}
	}
	return false
}

// preempting marks the reviews a turn of session on the turn endpoint preempts as preempted by session and returns them. With spare
// set, the reviews of the turn's own conversation (its session, or one it continues after compaction) are left running and returned
// as spared instead. A review that already ended or that another turn preempted is skipped, so each is marked once.
func (r *Reviews) preempting(profile, session string, turn provider.Identity, spare bool) (stopped, spared []*review) {
	r.mu.Lock()
	defer r.mu.Unlock()
	conversation := r.key(session)
	for _, held := range r.running {
		if !held.preemptible(profile) || !provider.SameEndpoint(turn, held.endpoint) {
			continue
		}
		if spare && r.key(held.Session) == conversation {
			spared = append(spared, held)
			continue
		}
		held.preempted = session
		stopped = append(stopped, held)
	}
	return stopped, spared
}

// halt cancels the runs of the preempted reviews; each one's end requeues it (ended or dispatch).
func (r *Reviews) halt(stopped []*review) {
	host := r.registry.Host()
	for _, held := range stopped {
		r.mu.Lock()
		hasRun := held.run != nil
		origin := cmp.Or(held.origin, held.Session)
		cancel := held.cancel
		r.mu.Unlock()
		if hasRun {
			host.CancelOf(held.profile, Source, origin, preemptReason)
		} else if cancel != nil {
			cancel()
		}
	}
}

// spare lets the spared reviews of session finish before its turn preempts them, until the first of: every one finished, the turn's
// background wait ends (ends), or the turn's ctx ends. It reports false when the turn's ctx ended, since a stopped turn preempts
// nothing. The wait counts as the turn's work and shows the session what it waits for (hooks.BackgroundWaiting).
func (r *Reviews) spare(ctx context.Context, session string, spared []*review, ends <-chan struct{}) bool {
	// A wait the turn already used up, or a turn already stopped, waits for nothing and shows nothing. A stop also ends the wait, so
	// ctx is looked at whenever ends closed.
	select {
	case <-ends:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	default:
	}
	log.Info().Str("session", session).Msg("Turn waits for the memory review of the session before starting")
	done := hooks.BackgroundWaiting(ctx)("Waiting for the memory review of this session to finish...")
	defer done()
	for _, held := range spared {
		select {
		case <-held.done:
		case <-ends:
			if ctx.Err() != nil {
				return false
			}
			log.Info().Str("session", session).Msg("The memory review of the session still runs, so the turn supersedes it")
			return true
		case <-ctx.Done():
			return false
		}
	}
	return ctx.Err() == nil
}

// requeue reschedules a preempted review up to requeues times.
func (r *Reviews) requeue(cfg *config.Config, held *review, after string) {
	if held.attempts >= requeues {
		log.Info().Str("session", held.Session).Msgf("Preempted background review dropped after %d requeues", requeues)
		return
	}
	host := r.registry.Host()
	r.mu.Lock()
	session := r.key(held.Session)
	if current, ok := r.running[session]; ok && current != held {
		r.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(host.Context())
	again := &review{Review: Review{Session: session, Attended: held.Attended}, profile: held.profile, scope: held.scope,
		focus: held.focus, attempts: held.attempts + 1, after: after, cancel: cancel, done: make(chan struct{})}
	r.running[session] = again
	r.mu.Unlock()
	log.Info().Str("session", again.Session).Int("attempt", again.attempts).Msg("Requeueing preempted background review")
	r.launch(ctx, cfg, again)
}

// endpoint returns the resolved base URL and whether it is a local or LAN server.
func (r *Reviews) endpoint(cfg *config.Config, name, base string) (string, bool) {
	local := false
	if instance, ok := r.providers.Instance(cfg, name); ok {
		base, local = cmp.Or(base, instance.Spec.BaseURL), instance.Spec.Local
	}
	return base, local || models.Local(base)
}

// identity normalizes provider and base URL for endpoint matching.
func identity(name, address string) provider.Identity {
	return provider.Identity{Provider: strings.ToLower(strings.TrimSpace(name)), Address: provider.RouteAddress(address)}
}

// Stop cancels queued and running reviews for profile and waits for them to finish.
func (r *Reviews) Stop(profile string) error {
	type active struct {
		held   *review
		origin string
		hasRun bool
	}
	r.mu.Lock()
	var list []active
	for _, held := range r.running {
		if held.profile == profile {
			if held.cancel != nil {
				held.cancel()
			}
			list = append(list, active{held: held, origin: cmp.Or(held.origin, held.Session), hasRun: held.run != nil})
		}
	}
	r.mu.Unlock()
	if len(list) == 0 {
		return nil
	}
	host := r.registry.Host()
	for _, item := range list {
		if item.hasRun {
			host.CancelOf(profile, Source, item.origin, "The profile stopped, so the review was stopped.")
		}
	}
	timer := time.NewTimer(stopWait)
	defer timer.Stop()
	for _, item := range list {
		select {
		case <-item.held.done:
		case <-timer.C:
			return nil
		}
	}
	return nil
}

// quiet waits for deferred sessions to go idle unless DeferNever is configured or the context closes.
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

// dispatch starts the forked review run with restricted tools and budget tracking.
func (r *Reviews) dispatch(ctx context.Context, cfg *config.Config, held *review) error {
	r.mu.Lock()
	target := r.key(held.Session)
	r.mu.Unlock()
	record, err := r.record(ctx, cfg, target)
	if err != nil {
		return err
	}
	route, effort, speed := r.route(cfg, record)
	address, local := r.endpoint(cfg, route.Provider, route.BaseURL)
	r.mu.Lock()
	held.endpoint, held.local, held.dispatching = identity(route.Provider, address), local, true
	r.mu.Unlock()
	budget := r.budget(ctx, cfg, route)
	text, allowed := held.scope.prompt(cfg, held.focus)
	// Notify watch whenever the review session stores an assistant reply.
	replied := make(chan struct{}, 1)
	host := r.registry.Host()
	// Hold r.mu until held.run is assigned so concurrent Of, Preempt, and Stop lookups serialize cleanly.
	r.mu.Lock()
	held.dispatching = false
	if preempted := held.preempted; preempted != "" {
		held.end()
		r.mu.Unlock()
		r.requeue(cfg, held, preempted)
		return nil
	}
	if err := ctx.Err(); err != nil {
		r.mu.Unlock()
		return err
	}
	origin := r.key(held.Session)
	held.Session, held.origin = origin, origin
	request := runner.Request{Profile: cfg.Profile(), Source: Source, Origin: origin, Title: "Memory review", From: origin,
		// Match character limit roughly to the token budget, leaving headroom for tool calls.
		FromLimit: budget, Text: text, Display: "Reviewing session for lessons to save", Provider: route.Provider, Model: route.Model,
		Effort: effort, Speed: speed, Settings: map[string]any{toolsconfig.Disabled: r.disabled(cfg, allowed)}, Unattended: true, Hidden: true,
		Steps: steps, Scope: held.scoped, Watch: func(step runner.Step) {
			if step.Message.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
				select {
				case replied <- struct{}{}:
				default:
				}
			}
		}}
	run, err := host.Dispatch(ctx, request, func(run *runner.Run) { r.ended(cfg, held, run) })
	if err != nil {
		r.mu.Unlock()
		return err
	}
	held.run = run
	r.mu.Unlock()
	host.Go(cfg.Profile(), func(ctx context.Context) { r.watch(ctx, cfg, held, budget, replied) })
	return nil
}

// route resolves the provider, model, effort, and speed for the review, falling back to the reviewed session.
func (r *Reviews) route(cfg *config.Config, session *sessionsv1.Session) (provider.Route, string, string) {
	held := auxiliary.Held(cfg, r.providers, memoryconfig.ReviewTask)
	if held.Missing != "" {
		log.Warn().Str("provider", held.Missing).
			Msg("Memory review references a missing provider, falling back to the session model")
	}
	if held.Provider == "" || held.Provider == session.GetProvider() {
		// Expand any ${VAR} placeholders in the recorded base URL.
		recorded := session.GetBaseUrl()
		base, _ := cfg.Expanded(recorded).(string)
		return provider.Route{Provider: session.GetProvider(), Model: cmp.Or(held.Model, session.GetModel()), BaseURL: base,
			Address: provider.Written{As: recorded, Read: base}}, held.Effort, held.Speed
	}
	return provider.Route{Provider: held.Provider, Model: held.Model}, held.Effort, held.Speed
}

// budget returns the maximum input tokens for the review run.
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

// disabled returns the tool disable list combining profile settings and non-review tools.
func (r *Reviews) disabled(cfg *config.Config, allowed []string) []string {
	disabled := cfg.GetStringSlice(toolsconfig.Disabled)
	for _, def := range r.tools.Tools() {
		if !slices.Contains(allowed, def.Name) && !slices.Contains(disabled, def.Name) {
			disabled = append(disabled, def.Name)
		}
	}
	return disabled
}

// watch cancels the review if cumulative input token usage exceeds budget.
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
			r.mu.Lock()
			origin := cmp.Or(held.origin, held.Session)
			r.mu.Unlock()
			host.CancelOf(cfg.Profile(), Source, origin, "Review stopped after exceeding its token budget.")
			return
		}
	}
}

// ended records review results, attributes usage to the reviewed session, deletes the review session, and notifies the user.
func (r *Reviews) ended(cfg *config.Config, held *review, run *runner.Run) {
	defer r.forget(held)
	r.mu.Lock()
	held.end()
	preempted := held.preempted
	target := r.key(held.Session)
	r.mu.Unlock()
	ctx := context.WithoutCancel(r.registry.Host().Context())
	session := cmp.Or(run.Reply.Session, run.Current())
	var messages []*sessionsv1.Message
	if store, err := r.store(cfg); err == nil && session != "" {
		if tip, err := store.Tip(ctx, target); err == nil && tip != "" {
			target = tip
		}
		if all, err := store.Messages(ctx, session, sessions.Model); err == nil {
			messages = own(all)
		}
		// Persists the review session record before settling so failures or interruptions are retried later instead of leaking transcripts.
		r.pend(cfg, pendingReview{Fork: session, Reviewed: target})
		r.settle(ctx, cfg)
	}
	if preempted != "" && (run.Reply.Halt == "" || run.Reply.Halt == runner.HaltAsked && strings.HasPrefix(run.Why(), preemptReason)) {
		if run.Reply.Halt != "" {
			r.requeue(cfg, held, preempted)
			return
		}
	}
	mode := cfg.GetString(memoryconfig.Notices)
	note := ""
	switch failure := run.Reply.Failure; {
	case failure != "":
		log.Warn().Str("session", target).Str("error", failure).Msg("session review did not finish")
		if held.Attended {
			note = "The session review did not finish: " + strs.Sentence(failure)
		}
	case mode == memoryconfig.NoticesOff && !held.Attended:
	default:
		note = SavedNote(Saved(messages, mode), mode == memoryconfig.NoticesVerbose)
		if note == "" && held.Attended {
			note = "The session review found nothing to save."
		}
	}
	if note != "" {
		r.note(cfg, target, note)
	}
}

// note appends a transcript notice once the reviewed session is idle.
func (r *Reviews) note(cfg *config.Config, session, text string) {
	host := r.registry.Host()
	host.Go(cfg.Profile(), func(ctx context.Context) {
		if err := host.Note(ctx, session, text); err != nil && !errors.Is(err, context.Canceled) {
			log.Debug().Str("session", session).Err(err).Msg("failed to post review summary note")
		}
	})
}

// forget removes held from the active review map and marks it done.
func (r *Reviews) forget(held *review) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running[held.Session] == held {
		delete(r.running, held.Session)
	}
	held.end()
}

// own returns assistant and tool messages produced after the review prompt.
func own(messages []*sessionsv1.Message) []*sessionsv1.Message {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].GetRole() == sessionsv1.Role_ROLE_USER {
			return messages[i+1:]
		}
	}
	return nil
}

// pendingReview is one review session still to settle: the session reviewed, how many of the review's spend entries are recorded
// already, out of how many, so none is recorded twice, and what is left is the review session's deletion once all are.
type pendingReview struct {
	Fork     string `json:"fork"`
	Reviewed string `json:"reviewed,omitempty"`
	Done     int    `json:"done,omitempty"`
	Total    int    `json:"total,omitempty"`
}

// pendingPath is where a profile keeps the review sessions it has still to settle.
func pendingPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "memory", "review-pending.json")
}

// pend records a review session to settle.
func (r *Reviews) pend(cfg *config.Config, p pendingReview) {
	file := pendingPath(cfg)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		log.Warn().Str("session", p.Fork).Err(err).Msg("Failed to record a review session to settle")
		return
	}
	if err := fsx.UpdateJSON(file, 0o600, func(list *[]pendingReview) error {
		if !slices.ContainsFunc(*list, func(kept pendingReview) bool { return kept.Fork == p.Fork }) {
			*list = append(*list, p)
		}
		return nil
	}); err != nil {
		log.Warn().Str("session", p.Fork).Err(err).Msg("Failed to record a review session to settle")
	}
}

// settle records spend for each pending review session (on the reviewed session or the daily ledger if deleted) and removes the
// review session. Failed items keep their progress and retry on the next review or turn end.
func (r *Reviews) settle(ctx context.Context, cfg *config.Config) {
	file := pendingPath(cfg)
	if !fsx.IsFile(file) {
		return
	}
	// Serialize settlement across goroutines and processes so usage entries are never recorded twice.
	release, held, err := fsx.TryLock(file + ".settling")
	if err != nil || !held {
		return
	}
	defer release()
	var pending []pendingReview
	if err := fsx.UpdateJSON(file, 0o600, func(list *[]pendingReview) error {
		pending = slices.Clone(*list)
		return nil
	}); err != nil || len(pending) == 0 {
		return
	}
	store, err := r.store(cfg)
	if err != nil {
		return
	}
	var left []pendingReview
	for _, p := range pending {
		if p.Total == 0 || p.Done < p.Total {
			done, total, err := reviewSpend(ctx, store, cfg.Profile(), p.Fork, p.Reviewed, p.Done, time.Now())
			p.Done, p.Total = done, total
			if err != nil {
				log.Warn().Str("session", p.Reviewed).Str("review", p.Fork).Err(err).
					Msg("Failed to record memory review spend, will retry later")
				left = append(left, p)
				continue
			}
		}
		if _, err := store.Delete(ctx, p.Fork); err != nil && !errors.Is(err, sessions.ErrNotFound) {
			log.Warn().Str("review", p.Fork).Err(err).Msg("Failed to delete memory review session, will retry later")
			left = append(left, p)
		}
	}
	if err := fsx.UpdateJSON(file, 0o600, func(list *[]pendingReview) error {
		// Review sessions recorded while this ran stay.
		rest := slices.DeleteFunc(*list, func(now pendingReview) bool {
			return slices.ContainsFunc(pending, func(was pendingReview) bool { return was.Fork == now.Fork })
		})
		*list = append(left, rest...)
		return nil
	}); err != nil {
		log.Debug().Err(err).Msg("failed to save the review sessions left to settle")
	}
}

// reviewSpend copies usage rows and remaining totals from fork and its lineage (starting at index from) onto the reviewed session,
// or onto the daily memory-review ledger (sessions.Ledger) if that session was deleted. Returns the recorded count and total count
// (both zero if fork no longer exists).
func reviewSpend(ctx context.Context, store sessions.Store, profile, fork, reviewed string, from int, now time.Time) (done, total int,
	err error) {
	chain, err := store.Lineage(ctx, fork)
	if err != nil || len(chain) == 0 {
		chain = []string{fork}
	}
	var entries []sessions.Spend
	for _, seg := range chain {
		// Get blocks until queued usage writes are flushed, ensuring complete counters and rows.
		session, err := store.Get(ctx, seg)
		if err != nil {
			if errors.Is(err, sessions.ErrNotFound) {
				continue
			}
			return from, 0, err
		}
		rows, err := store.Usages(ctx, []string{seg})
		if err != nil {
			return from, 0, err
		}
		for _, call := range carried(session, rows, profile) {
			entries = append(entries, sessions.Spend{Task: memoryconfig.ReviewTask, Call: call})
		}
	}
	done, err = sessions.Attribute(ctx, store, entries, from, func(retired bool) (string, error) {
		if !retired && reviewed != "" {
			if tip, err := store.Tip(ctx, reviewed); err == nil && tip != "" {
				return tip, nil
			}
			return reviewed, nil
		}
		return sessions.Ledger(ctx, store, profile, Source, "Memory review", sessions.LedgerReview, now)
	})
	return done, len(entries), err
}

// carried converts a review session's usage rows and counter remainders into AuxiliaryCall entries.
func carried(session *sessionsv1.Session, rows []insights.Row, profile string) []sessions.AuxiliaryCall {
	var out []sessions.AuxiliaryCall
	// Usage already accounted for by the review session's own counters.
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

// ownRow reports whether a usage row is included in the session's own counters.
func ownRow(row insights.Row) bool {
	return row.Task == "" || row.Task == speechconfig.VoiceChat || row.Calls == 0 && row.Tokens() == 0 && row.Reasoning == 0
}

// carry splits a single usage row into AuxiliaryCall entries, preserving unpriced and included call counts.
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
	whole.Calls, whole.Estimated, whole.Actual, whole.CostSource = row.Calls-unpriced-included, row.Cost, row.Actual, row.CostSource
	switch {
	case whole.Calls > 0 && row.CostStatus != "" && row.CostStatus != insights.Unpriced && row.CostStatus != insights.Included:
		whole.CostStatus = row.CostStatus
	case whole.Calls > 0:
		whole.CostStatus = insights.Estimated
	case row.Calls > 0:
		// All calls were already split above, so emit remaining tokens without a call count.
	case row.Unpriced > 0:
		whole.CostStatus = insights.Unpriced
	case row.Included > 0:
		whole.CostStatus = insights.Included
	case row.CostStatus != "":
		whole.CostStatus = row.CostStatus
	}
	if whole.Calls > 0 || whole.Tokens.Any() || whole.Estimated != 0 || whole.Actual != 0 {
		out = append(out, whole)
	}
	return out
}

// sum adds two insights.Usage structs field by field.
func sum(a, b insights.Usage) insights.Usage {
	return insights.Usage{Calls: a.Calls + b.Calls, Input: a.Input + b.Input, Output: a.Output + b.Output, CacheRead: a.CacheRead + b.CacheRead,
		CacheWrite: a.CacheWrite + b.CacheWrite, Reasoning: a.Reasoning + b.Reasoning, Cost: a.Cost + b.Cost, Actual: a.Actual + b.Actual,
		Unpriced: a.Unpriced + b.Unpriced, Included: a.Included + b.Included}
}

// beyond returns total - rows when the difference exceeds floating-point rounding.
func beyond(total, rows float64) float64 {
	if rest := total - rows; rest > negligible {
		return rest
	}
	return 0
}
