// Reviews of a conversation for what to keep: each one a run of the runner host in a session that starts from the conversation reviewed,
// with only the memory and skill tools, file reading and search and the tools the profile adds, which tells the session what it saved once
// it ended
package runner

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/memory"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/skills"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Source of the runs that review a conversation, whose turns memory never keeps
const Source = "memory_review"

// Most model calls of a review
const steps = 16

// How often a review held for a quiet session looks again, and a review going on is looked at for what it sent
const tick = 2 * time.Second

// Input tokens a whole review may send when the profile names no budget: a share of the model's window, at most the cap, and the budget
// when the window is not known
const (
	windowShare = 0.75
	budgetCap   = 600_000
	budgetUnset = 120_000
)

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
	// Session whose conversation it reviews, which its writes are for
	Session string
	// The user asked for it, so what it deletes is not held for approval
	Attended bool
}

// A review the host follows: the profile it is of, the run it goes on in once it started, what stops its wait for a quiet session, and
// what closes once it ended
type review struct {
	Review
	profile string
	run     *runner.Run
	cancel  context.CancelFunc
	done    chan struct{}
}

// Counts of a session since its last review: turns since the memory tool last wrote, tool calls since skill_manage last did
type count struct {
	turns, calls int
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
	// Reviews going on, by the session they review
	running map[string]*review
}

func Register(registry *runner.Registry, toolset *tools.Registry, stores *sessions.Registry, providers *provider.Registry,
	catalog *models.Registry) *Reviews {
	r := &Reviews{registry: registry, tools: toolset, sessions: stores, providers: providers, models: catalog, counts: map[string]*count{},
		running: map[string]*review{}}
	registry.Register(r)
	stores.OnRelease(r.release)
	return r
}

func (*Reviews) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "Memory review"}}
}

// Key of a setting of the review task
func taskKey(name string) string { return auxiliary.Task{Name: memoryconfig.ReviewTask}.Key(name) }

// Counts a call of the session: the memory tool and skill_manage reset what the reviews wait for, every other call counts toward a review
// of the skills
func (r *Reviews) Called(session, tool string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.count(session)
	switch tool {
	case "memory":
		c.turns = 0
	case skills.ManageTool:
		c.calls = 0
	default:
		c.calls++
	}
}

func (r *Reviews) count(session string) *count {
	c := r.counts[session]
	if c == nil {
		c = &count{}
		r.counts[session] = c
	}
	return c
}

// Lets go of the counts of a session closed or deleted
func (r *Reviews) release(_ context.Context, session string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.counts, session)
}

// Counts the finished turn and starts a review once enough turns or tool calls passed since the agent last wrote memory or a skill
func (r *Reviews) Tick(cfg *config.Config, session string) {
	memoryEvery, skillsEvery := cfg.GetInt(memoryconfig.NudgeInterval), cfg.GetInt(skillsconfig.CreationNudge)
	r.mu.Lock()
	c := r.count(session)
	c.turns++
	notes := memoryEvery > 0 && c.turns >= memoryEvery && len(memory.StoreOf(cfg).On()) > 0
	learned := skillsEvery > 0 && c.calls >= skillsEvery
	if notes {
		c.turns = 0
	}
	if learned {
		c.calls = 0
	}
	r.mu.Unlock()
	if !cfg.GetBool(taskKey(memoryconfig.ReviewEnabled)) || !notes && !learned {
		return
	}
	scope := Both
	switch {
	case !learned:
		scope = Memory
	case !notes:
		scope = Skills
	}
	if _, err := r.Start(cfg, session, scope, "", false); err != nil {
		log.Debug().Str("session", session).Err(err).Msg("a review of the conversation did not start")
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

// Starts a review of the session's conversation in the background, one at a time for a session; one the user did not ask for waits while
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
	held := &review{Review: Review{Session: session, Attended: attended}, profile: cfg.Profile(), done: make(chan struct{})}
	r.running[session] = held
	r.mu.Unlock()
	host.Go(cfg.Profile(), func(ctx context.Context) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		r.mu.Lock()
		held.cancel = cancel
		r.mu.Unlock()
		if !attended && !r.quiet(ctx, cfg, session) {
			r.forget(held)
			return
		}
		if err := r.dispatch(ctx, cfg, held, scope, focus); err != nil {
			r.forget(held)
			log.Warn().Str("session", session).Err(err).Msg("a review of the conversation did not start")
			if attended {
				r.note(cfg, session, "The review of this conversation did not start. "+strs.Sentence(err.Error()))
			}
		}
	})
	return true, nil
}

// Gives up the reviews of the profile still waiting for a quiet session before its folder moves or goes; those running are runs, which the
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

// Waits while the session replies, when the profile says a review waits for that, at most as long as it says; false when icebath stops
// first
func (r *Reviews) quiet(ctx context.Context, cfg *config.Config, session string) bool {
	if cfg.GetString(taskKey(memoryconfig.ReviewDefer)) == memoryconfig.DeferNever {
		return true
	}
	host := r.registry.Host()
	deadline := time.Now().Add(cfg.GetDuration(taskKey(memoryconfig.ReviewDeferAge)))
	for !host.Idle(session) && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(tick):
		}
	}
	return true
}

func (r *Reviews) store(cfg *config.Config) (sessions.Store, error) {
	return r.sessions.Of(cfg)
}

// Starts the run of the review: a session made from the conversation reviewed, which no list of sessions shows, as much of it carried over
// as the budget allows, on the model the review task is held to, with every tool off but those the review may call; the skill tools hold
// its writes to the guards of a review
func (r *Reviews) dispatch(ctx context.Context, cfg *config.Config, held *review, scope Scope, focus string) error {
	store, err := r.store(cfg)
	if err != nil {
		return err
	}
	record, err := store.Get(ctx, held.Session)
	if err != nil {
		return err
	}
	route, effort, speed := r.route(cfg, record)
	budget := r.budget(ctx, cfg, route)
	text, allowed := scope.prompt(cfg, focus)
	request := runner.Request{Profile: cfg.Profile(), Source: Source, Origin: held.Session, Title: "Memory review", From: held.Session,
		// As many characters of the conversation as the budget has tokens, about a quarter of it, leaving room for the review's own calls
		FromLimit: budget, Text: text, Display: "Reviewing the conversation for what to keep", Provider: route.Provider, Model: route.Model,
		Effort: effort, Speed: speed, Settings: map[string]any{toolsconfig.Disabled: r.disabled(cfg, allowed)}, Unattended: true, Hidden: true,
		Steps: steps, Scope: func(ctx context.Context) context.Context { return skills.As(skills.Review(ctx), skills.ActorAgent) }}
	host := r.registry.Host()
	// The lock is held until the run is known, so the memory tool asking whose run a session is waits for it
	r.mu.Lock()
	defer r.mu.Unlock()
	run, err := host.Dispatch(ctx, request, func(run *runner.Run) { r.ended(cfg, held, run) })
	if err != nil {
		return err
	}
	held.run = run
	host.Go(cfg.Profile(), func(ctx context.Context) { r.watch(ctx, cfg, held, budget) })
	return nil
}

// Provider, model and effort of a review: those the review task is held to, else the reviewed session's own; and the speed of the review
// task, normal where it names none. A provider the task names that the profile no longer has gives way to the session's, with the model
// chosen for it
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

// Most input tokens the whole review may send: the profile's budget, else a share of the model's window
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

// Looks at what the review's session sent every so often until the review ended, stopping it once that passes the budget
func (r *Reviews) watch(ctx context.Context, cfg *config.Config, held *review, budget int) {
	host := r.registry.Host()
	store, err := r.store(cfg)
	if err != nil {
		return
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		select {
		case <-held.done:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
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

// Tells the session what the review saved, counts what it spent to the session reviewed, and deletes the review's own session
func (r *Reviews) ended(cfg *config.Config, held *review, run *runner.Run) {
	defer r.forget(held)
	ctx := context.WithoutCancel(r.registry.Host().Context())
	session := cmp.Or(run.Reply.Session, run.Current())
	var messages []*sessionsv1.Message
	if store, err := r.store(cfg); err == nil && session != "" {
		if all, err := store.Messages(ctx, session, sessions.Model); err == nil {
			messages = own(all)
		}
		spent(ctx, store, session, held.Session)
		if _, err := store.Delete(ctx, session); err != nil {
			log.Debug().Str("session", session).Err(err).Msg("the session of a review was not deleted")
		}
	}
	mode := cfg.GetString(memoryconfig.Notices)
	note := ""
	switch failure := run.Reply.Failure; {
	case failure != "":
		log.Warn().Str("session", held.Session).Str("error", failure).Msg("a review of the conversation did not finish")
		if held.Attended {
			note = "The review of this conversation did not finish. " + strs.Sentence(failure)
		}
	case mode == memoryconfig.NoticesOff && !held.Attended:
	default:
		note = SavedNote(Saved(messages, mode), mode == memoryconfig.NoticesVerbose)
		if note == "" && held.Attended {
			note = "The review of this conversation found nothing to save."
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
	select {
	case <-held.done:
	default:
		close(held.done)
	}
}

// Messages the review wrote: those after the last message of the person, which is the review's own prompt
func own(messages []*sessionsv1.Message) []*sessionsv1.Message {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].GetRole() == sessionsv1.Role_ROLE_USER {
			return messages[i+1:]
		}
	}
	return nil
}

// Counts what the review's session spent to the session reviewed, under the review task
func spent(ctx context.Context, store sessions.Store, fork, reviewed string) {
	session, err := store.Get(ctx, fork)
	if err != nil {
		return
	}
	usage := session.GetUsage()
	if usage.GetInput() == 0 && usage.GetOutput() == 0 && usage.GetApiCalls() == 0 {
		return
	}
	billed := sessions.Billing{Model: session.GetModel(), Provider: session.GetProvider(), BaseURL: session.GetBaseUrl()}
	if err := store.RecordUsage(ctx, reviewed, billed, memoryconfig.ReviewTask, usage); err != nil {
		log.Debug().Str("session", reviewed).Err(err).Msg("a review was not counted to its session")
	}
}
