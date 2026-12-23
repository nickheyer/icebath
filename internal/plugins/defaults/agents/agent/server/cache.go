package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/promptcache"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/insights"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// cacheWarmTask is the billing and reporting task name for prompt cache keep-alives.
const cacheWarmTask = "cache_warm"

// accountWait bounds how long recording a keep-alive's usage and pricing may take, unless the agent's accounting says otherwise.
const accountWait = 10 * time.Second

// accountTimeout returns how long recording usage and pricing may take: the agent's accounting, else accountWait.
func (a *Agent) accountTimeout() time.Duration {
	return cmp.Or(a.accounting, accountWait)
}

var (
	// errCacheReleased indicates the session is no longer active in this process.
	errCacheReleased = errors.New("Session is no longer open here, so its prompt cache keep-alive stopped.")
	// errCacheMoved indicates a route change (such as credential renewal) moved off the cached prefix.
	errCacheMoved = errors.New("Renewed credential changed the route off the cached prefix, so the prompt cache keep-alive stopped.")
)

// cacheOwner implements prompt cache ownership for Agent sessions: replaying keep-alives, billing usage,
// reporting prompt/route state, running cache-edge actions, and publishing updates.
type cacheOwner struct{ a *Agent }

// Replay resends a keep-alive on the live session route under cache_warm auxiliary hooks, renewing credentials if due.
// Returns errCacheMoved on route mismatch and preserves transport.ErrUnbounded so the host can release its reservation.
func (o cacheOwner) Replay(ctx context.Context, session string, sent *provider.Sent, cap int) (*provider.Response, provider.Route, error) {
	a := o.a
	r := a.here(session)
	if r == nil {
		return nil, provider.Route{}, errors.Join(promptcache.ErrHeld, errCacheReleased)
	}
	// Suppress keep-alives after a turn interrupt because the upstream run is no longer current.
	r.mu.Lock()
	refused := r.cacheRefused()
	r.mu.Unlock()
	if refused != "" {
		return nil, provider.Route{}, promptcache.ErrHeld
	}
	// Only the process owning the session keeps its prompt cache warm.
	var other *sessions.Elsewhere
	if err := a.elsewhere(session); errors.As(err, &other) {
		return nil, provider.Route{}, errors.Join(promptcache.ErrHeld, err)
	}
	settings := a.settings(r)
	_, live, err := a.step(ctx, r)
	if err != nil {
		return nil, provider.Route{}, err
	}
	if promptcache.RouteOf(live) != promptcache.RouteOf(sent.Route) {
		return nil, live, errCacheMoved
	}
	// Only renew an unauthorized credential and retry the keep-alive while the run still admits it.
	if keeper := live.Keeper; keeper != nil && keeper.Replace != nil {
		admitted := *keeper
		admitted.Replace = func(ctx context.Context) (string, bool) {
			if !promptcache.Admitted(ctx) {
				return "", false
			}
			key, ok := keeper.Replace(ctx)
			return key, ok && promptcache.Admitted(ctx)
		}
		live.Keeper = &admitted
	}
	// Replayed keep-alives preserve the run's data-use restrictions.
	r.mu.Lock()
	turn := hooks.TurnOf(ctx)
	turn.DataUse = slices.Clone(r.uses)
	r.mu.Unlock()
	ctx = hooks.WithTurn(ctx, turn)
	answered := a.cacheHooks(ctx, r, settings, live, sent, cap)
	response, err := a.transports.Replay(ctx, settings, live, sent, cap)
	answered(response, err)
	return response, live, err
}

// Account records keep-alive token usage and cost under cache_warm (separate from turn counters) along with the folded clock event.
// Returns the billed amount and whether pricing was known.
func (o cacheOwner) Account(session string, route provider.Route, usage provider.Usage, tier string, event *promptcache.Event) (float64, bool) {
	a := o.a
	ctx, cancel := context.WithTimeout(context.WithoutCancel(a.ctx), a.accountTimeout())
	defer cancel()
	r := a.here(session)
	store, storeErr := a.store()
	profile, source := "", ""
	var settings *config.Config
	switch {
	case r != nil:
		settings = a.settings(r)
		profile = r.profileName()
		r.mu.Lock()
		source = r.surface
		r.mu.Unlock()
	case storeErr == nil:
		record, err := store.Get(ctx, session)
		if err != nil {
			return 0, false
		}
		profile, source = record.GetProfile(), surfaceOf(record)
		settings = a.config.In(profile)
	default:
		return 0, false
	}
	cost := a.models.Host().Cost(ctx, settings, route, usage.WithWriteTier(tier))
	log.Info().Str("session", session).Msg(callLine(route, cacheWarmTask, 0, &usage, true, 0, nil))
	if storeErr != nil {
		return cost.Amount(), cost.USD != nil
	}
	billed := &sessions.BillingRoute{Model: route.Model, HasModel: route.Model != "", Provider: route.Provider, BaseURL: route.Shown()}
	if cost.Status == insights.Included {
		billed.Mode = includedMode
	}
	delta := sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: usage.Input, Output: usage.Output, CacheRead: usage.CacheRead,
		CacheWrite: usage.CacheWrite, Reasoning: usage.Reasoning}, Calls: 1, Estimated: cost.Amount(), CostStatus: cost.Status,
		CostSource: cost.Source, PricingVersion: cost.Version, Route: billed, Source: source, Profile: profile, Task: cacheWarmTask,
		Clock: event.JSON()}
	if r == nil || !a.recordUsage(ctx, store, r, delta) {
		if err := store.QueueUsage(ctx, session, delta); err != nil {
			log.Debug().Str("session", session).Err(err).Msg("Token persistence failed")
		}
	}
	return cost.Amount(), cost.USD != nil
}

// Witness returns the session's current context generation, compression count, and route for prompt cache tracking.
func (o cacheOwner) Witness(session string) promptcache.Witness {
	a := o.a
	generation := promptcache.StorageUnavailable
	if store, err := a.store(); err == nil {
		if count, err := store.CacheGeneration(a.ctx, session); err == nil {
			generation = count
		}
	}
	witness := promptcache.Witness{Session: session, Generation: generation}
	r := a.here(session)
	if r == nil {
		return witness
	}
	witness.Profile = r.profileName()
	witness.Route = promptcache.RouteOf(a.cacheRoute(r))
	if a.contexts != nil {
		if engine := a.contexts.Engine(session); engine != nil {
			witness.Rewrites = engine.Status().Compressions
		}
	}
	return witness
}

// Act runs a claimed cache-edge action (compaction or offload) for an idle session, skipping sessions with an active turn.
func (o cacheOwner) Act(session, _ string) {
	a := o.a
	r := a.here(session)
	if r == nil {
		return
	}
	// Skip sessions owned by another process.
	var other *sessions.Elsewhere
	if err := a.elsewhere(session); errors.As(err, &other) {
		return
	}
	r.mu.Lock()
	busy := r.cacheTurn || r.cx.running
	r.mu.Unlock()
	if busy {
		return
	}
	chat := a.cacheChat(r)
	if chat == nil {
		return
	}
	if action := chat.Claim(false, time.Now(), a.cacheSize(r), a.cachePace(r)); action != "" {
		a.cacheEdge(r, action)
	}
}

// Changed publishes the updated state of a session after a keep-alive.
func (o cacheOwner) Changed(session string) {
	if r := o.a.here(session); r != nil {
		o.a.changed(r)
	}
}

// Diverged identifies where a request stopped extending the previous request's prefix (e.g., unknown, truncated, or the changed piece kind).
type Diverged struct {
	Profile, Piece string
}

// Diverging registers a callback invoked when a reply's request diverges from the previous prefix.
func (a *Agent) Diverging(tell func(Diverged)) {
	a.diverging.Store(&tell)
}

// cacheChat returns the session's prompt cache entry, restoring its stored clock on first access. Caller must not hold r.mu.
func (a *Agent) cacheChat(r *run) *promptcache.Chat {
	session := r.sessionID()
	if a.cache == nil || session == "" {
		return nil
	}
	chat := a.cache.Chat(session)
	chat.Use(a.settings(r))
	r.mu.Lock()
	restored := r.restoredClock == session
	r.mu.Unlock()
	if !restored {
		a.restoreClock(r, chat, session)
	}
	return chat
}

// restoreClock loads the stored cache clock for the session or initializes the fallback window from its route. Store read errors are retried on the next access.
func (a *Agent) restoreClock(r *run, chat *promptcache.Chat, session string) {
	store, err := a.store()
	if err != nil {
		return
	}
	clock, err := store.CacheClock(a.ctx, session)
	if err != nil {
		return
	}
	settings := a.settings(r)
	route := a.cacheRoute(r)
	source := a.cachePace(r).Source
	marked := a.transports.CachesPrompts(a.ctx, a.models.Host(), settings, route, source)
	tier := a.transports.CacheTime(settings, &provider.Request{Model: route.Model, Source: source, CacheTier: chat.Tier(), Config: settings}, route)
	// When the provider previously rejected the longer TTL, use the shorter cache TTL.
	if _, refused := a.facts(a.ctx, settings, route).Remedy(transport.FieldCacheTTL); refused && tier != "" {
		tier = transportconfig.CacheShort
	}
	chat.Restore(clock, promptcache.Fallback{Route: promptcache.RouteOf(route), Marked: marked, Tier: tier,
		Ceiling: a.transports.Ceiling(settings, route)})
	r.mu.Lock()
	r.restoredClock = session
	r.mu.Unlock()
}

// cacheReply folds a turn's response into the session's cache clock, emits divergence events, and arms keep-alives.
// Caller must not hold r.mu.
func (a *Agent) cacheReply(r *run, route provider.Route, request *provider.Request, response *provider.Response) {
	chat := a.cacheChat(r)
	if chat == nil || response == nil {
		return
	}
	settings := request.Config
	if settings == nil {
		settings = a.settings(r)
	}
	var usage provider.Usage
	if response.Usage != nil {
		usage = *response.Usage
	}
	if a.transports.Holds(route) {
		event := chat.Unobserved(usage, route, promptcache.ReasonRuntime)
		r.mu.Lock()
		r.clock, r.diverged = event, ""
		r.mu.Unlock()
		return
	}
	spec, _ := a.providers.RouteSpec(route)
	var evicts time.Duration
	if spec.Evicts != nil {
		evicts = spec.Evicts(settings, route)
	}
	event, diverged := chat.FoldReply(promptcache.Fold{Usage: usage, Route: route, Sent: response.Sent, Upstream: response.Upstream,
		Ceiling: a.transports.Ceiling(settings, route), Local: route.Local || models.Local(route.BaseURL), Evicts: evicts})
	r.mu.Lock()
	r.clock, r.diverged = event, diverged
	turn, refused := r.userTurns, r.cacheRefused()
	r.mu.Unlock()
	if tell := a.diverging.Load(); tell != nil && diverged != "" {
		(*tell)(Diverged{Profile: r.profileName(), Piece: diverged})
	}
	if refused == "" {
		chat.Arm(response.Sent, response, turn, a.cachePace(r))
	}
}

// cacheRefused reports why keep-alives are currently suppressed (caller locks r.mu), or "" if allowed.
func (r *run) cacheRefused() string {
	switch {
	case r.mix != nil:
		return "mixture of agents"
	case r.halt != "":
		return "turn interrupted"
	}
	return ""
}

// cacheTier returns the active automatic prompt cache TTL tier for the session, or "" to use the transport default.
func (a *Agent) cacheTier(r *run) string {
	if chat := a.cacheChat(r); chat != nil {
		return chat.Tier()
	}
	return ""
}

// sending returns a callback that arms in-flight keep-alives as each request attempt goes out, or nil for provider-managed routes.
func (a *Agent) sending(r *run, route provider.Route) func(provider.Sent) {
	chat := a.cacheChat(r)
	if chat == nil || a.transports.Holds(route) {
		return nil
	}
	return func(sent provider.Sent) {
		r.mu.Lock()
		turn, refused := r.userTurns, r.cacheRefused()
		r.mu.Unlock()
		if refused != "" {
			// Cancel previously armed keep-alives even if a new attempt starts.
			chat.Cancel(refused)
			return
		}
		chat.ArmInFlight(&sent, turn)
	}
}

// cacheTurnStart blocks cache-edge actions during a turn, initializes the turn's cache tier, and upgrades short-TTL chats after a pause.
func (a *Agent) cacheTurnStart(r *run) {
	r.mu.Lock()
	r.cacheTurn = true
	r.mu.Unlock()
	chat := a.cacheChat(r)
	if chat == nil {
		return
	}
	settings := a.settings(r)
	_, route, err := a.currentBy(r, a.viewing(r))
	if err != nil {
		route = a.cacheRoute(r)
	}
	pace := a.cachePace(r)
	auto := strings.ToLower(strings.TrimSpace(settings.GetString(transportconfig.PromptCacheTTL))) == transportconfig.CacheAuto
	chat.StartTier(auto, a.transports.CacheTime(settings, &provider.Request{Model: route.Model, Source: pace.Source, Config: settings}, route))
	chat.Upgrade(time.Now(), pace)
}

// cacheTurnEnd unblocks cache-edge actions after a turn ends and cancels keep-alives if the turn was interrupted.
func (a *Agent) cacheTurnEnd(r *run) {
	r.mu.Lock()
	r.cacheTurn = false
	interrupted := r.halt != ""
	r.mu.Unlock()
	chat := a.cacheChat(r)
	if chat == nil {
		return
	}
	if interrupted {
		chat.Cancel("turn interrupted")
	}
	chat.EndTurn()
}

// cacheTools notifies the prompt cache whether tool calls are currently running so keep-alives can account for turn wait time.
func (a *Agent) cacheTools(r *run, running bool) {
	if chat := a.cacheChat(r); chat != nil {
		chat.Tools(running)
	}
}

// cacheRelease claims and runs any due cache-edge action (compaction or cold-cache offload) in the background before dropping the
// in-memory cache entry. Closed or transferred sessions drop immediately.
func (a *Agent) cacheRelease(r *run) {
	chat := a.cacheChat(r)
	if chat == nil {
		return
	}
	session := r.sessionID()
	release := func() {
		if a.here(session) == nil {
			a.cache.Drop(session)
		}
	}
	store, err := a.store()
	if err != nil || a.ctx.Err() != nil {
		release()
		return
	}
	if record, err := store.Get(a.ctx, session); err != nil || record.GetEnded() != nil ||
		record.GetOwner() != nil && !record.GetOwner().GetHere() {
		release()
		return
	}
	action := chat.Claim(true, time.Now(), a.cacheSize(r), a.cachePace(r))
	if action == "" {
		release()
		return
	}
	if !a.outside(func() {
		a.cacheEdge(r, action)
		release()
	}) {
		release()
	}
}

// cacheDrop removes the session's prompt cache entry without running an edge action when the conversation ends.
func (a *Agent) cacheDrop(r *run) {
	if session := r.sessionID(); a.cache != nil && session != "" && a.here(session) == nil {
		a.cache.Drop(session)
	}
}

// cacheCarry transfers a session's prompt cache state to the continuation session created by compaction.
func (a *Agent) cacheCarry(previous, next string) {
	if a.cache != nil {
		a.cache.Carry(previous, next)
	}
}

// cacheCold reports whether rewriting session history would not break an active prompt cache.
func (a *Agent) cacheCold(r *run) bool {
	chat := a.cacheChat(r)
	return chat != nil && promptcache.IsCold(chat, time.Now())
}

// cacheMoved reports whether the session route changed since the last reply that accessed the prompt cache.
func (a *Agent) cacheMoved(r *run) bool {
	chat := a.cacheChat(r)
	if chat == nil {
		return false
	}
	window, _ := chat.Snapshot()
	return promptcache.Moved(window)
}

// promptCacheState builds the protobuf PromptCache view for the session, or nil if no cache was used.
func (a *Agent) promptCacheState(r *run) *agentv1.PromptCache {
	shown := a.cacheShown(r)
	w := shown.window
	if w == nil {
		return nil
	}
	until, state := promptcache.WarmUntil(w, shown.inFlight)
	out := &agentv1.PromptCache{Tier: w.Tier, Confidence: string(w.Confidence), Reason: w.Reason, WarmingOff: shown.off,
		Learned: a.learnedRule(r, w), TierPending: shown.pending, State: state.String()}
	for _, at := range []struct {
		when time.Time
		into **timestamppb.Timestamp
	}{{w.Guaranteed, &out.GuaranteedUntil}, {w.Estimated, &out.EstimatedUntil}, {w.Refreshed, &out.RefreshedAt}} {
		if !at.when.IsZero() {
			*at.into = timestamppb.New(at.when)
		}
	}
	if state == promptcache.Live {
		out.WarmUntil = timestamppb.New(until)
	}
	return out
}

// contextLine formats the prompt cache status line for /context, or "" if no cache was used.
func (a *Agent) contextLine(r *run) string {
	shown := a.cacheShown(r)
	if shown.window == nil {
		return ""
	}
	return promptcache.Line(shown.window, promptcache.LineExtras{Pending: shown.pending, Learned: a.learnedRule(r, shown.window),
		WarmingOff: shown.off}, time.Now())
}

// usageLine formats the prompt cache status line for /usage, or "" if unknown.
func (a *Agent) usageLine(r *run) string {
	shown := a.cacheShown(r)
	until, state := promptcache.WarmUntil(shown.window, shown.inFlight)
	return promptcache.UsageLine(until, state, time.Now())
}

// cacheShown stores the current prompt cache snapshot, in-flight keep-alive timestamp, pending 1h upgrade flag, and disabled state.
type cacheShown struct {
	window       *promptcache.Window
	inFlight     time.Time
	pending, off bool
}

// cacheShown reads the session's prompt cache from the active entry if running locally, or from the stored clock otherwise.
func (a *Agent) cacheShown(r *run) cacheShown {
	var shown cacheShown
	if !r.reading && a.here(r.sessionID()) == r {
		if chat := a.cacheChat(r); chat != nil {
			shown.window, shown.inFlight = chat.Snapshot()
			shown.pending, shown.off = chat.Pending(), chat.Disabled()
			return shown
		}
	}
	store, err := a.store()
	if err != nil {
		return shown
	}
	session := r.sessionID()
	clock, err := store.CacheClock(a.ctx, session)
	if err != nil || clock == nil {
		return shown
	}
	r.mu.Lock()
	record := r.known
	r.mu.Unlock()
	saved := provider.Route{Provider: record.GetProvider(), BaseURL: record.GetBaseUrl(), Model: record.GetModel()}
	shown.window = promptcache.StoredWindow(clock.Text, session, clock.Generation, saved)
	return shown
}

// learnedRule returns the learned caching behavior label (no-cache, write-on-hit, or short-lived) for the session route.
func (a *Agent) learnedRule(r *run, w *promptcache.Window) string {
	if a.cache == nil || w == nil {
		return ""
	}
	route := a.cacheRoute(r)
	if route.Model == "" {
		return ""
	}
	explicit := a.transports.CachesPrompts(a.ctx, a.models.Host(), a.settings(r), route, a.cachePace(r).Source)
	return promptcache.DisplayRule(a.cache.Routes().In(r.profileName()).Rule(route, explicit, promptcache.TierLife(w.Tier), time.Now()))
}

// cacheRoute returns the session's own base route (excluding mixture acting models or voice-mode models).
func (a *Agent) cacheRoute(r *run) provider.Route {
	route, _ := a.ownBy(r, a.viewing(r))
	return route
}

// cachePace returns the pacing metadata for the session's prompt cache.
func (a *Agent) cachePace(r *run) promptcache.Pace {
	finite := r.finite.Load()
	r.mu.Lock()
	defer r.mu.Unlock()
	return promptcache.Pace{Delegate: r.child != nil || r.delegated, Side: r.known.GetSource() == backgroundSource, Skip: r.forkTag != "",
		Finite: finite || r.oneshot, Source: surfaceOf(r.known)}
}

// cacheSize collects the session's context-engine thresholds, token counts, baseline, and block status for cache-edge decisions.
func (a *Agent) cacheSize(r *run) promptcache.Size {
	settings := a.settings(r)
	size := promptcache.Size{Enabled: settings.GetBool(contextsconfig.Enabled), Blocked: "no_compressor"}
	if _, route, err := a.currentBy(r, a.viewing(r)); err == nil {
		size.Holder = a.transports.Holds(route)
	}
	session := r.sessionID()
	var engine contexts.Engine
	if a.contexts != nil {
		engine = a.contexts.Engine(session)
	}
	if engine == nil {
		return size
	}
	status := engine.Status()
	size.Threshold, size.Context, size.Baseline, size.Floor, size.Blocked = status.Threshold, max(status.LastPrompt, 0), status.Baseline,
		status.Floor, ""
	switch {
	case status.Awaiting:
		size.Blocked = "awaiting_usage"
	case status.Cooldown:
		size.Blocked = "cooldown"
	}
	store, err := a.store()
	if err != nil {
		return size
	}
	history, err := store.Messages(a.ctx, session, sessions.Model)
	if err != nil {
		return size
	}
	p, shown := r.pricing(), sent(history)
	size.Rough = requestTokens(p, nil, shown, nil)
	if size.Baseline == 0 {
		// If no compaction ran in this process, derive the baseline from the latest summary message plus the floor.
		for i := len(shown) - 1; i >= 0; i-- {
			if contexts.IsSummary(shown[i]) {
				size.Baseline = requestTokens(p, nil, shown[:i+1], nil) + status.Floor
				break
			}
		}
	}
	return size
}

// cacheEdge runs the claimed cache-edge compaction or cold-cache offload for an idle session with at least manualMinimum messages.
func (a *Agent) cacheEdge(r *run, action string) {
	ctx := a.ctx
	session := r.sessionID()
	store, err := a.store()
	if err != nil {
		return
	}
	history, err := store.Messages(ctx, session, sessions.Model)
	if err != nil || len(history) < manualMinimum {
		return
	}
	// Skip if a turn started while reading history.
	r.mu.Lock()
	busy := r.cacheTurn || r.cx.running
	r.mu.Unlock()
	if busy {
		return
	}
	stored := false
	switch action {
	case promptcache.Compact:
		if stored, err = a.edgeCompact(ctx, r, history); err != nil && ctx.Err() == nil {
			log.Warn().Str("session", session).Err(err).Msg("Pre-expiry prompt cache compaction failed")
		}
	case promptcache.Offload:
		if a.cacheCold(r) {
			if stored, err = a.offloadCold(ctx, r, a.settings(r)); err != nil {
				log.Debug().Str("session", session).Err(err).Msg("Idle session offload could not read session history")
			}
		}
	}
	if stored {
		log.Info().Str("session", session).Str("action", action).Msg("Shortened idle session history at prompt cache boundary")
	}
}

// edgeCompact summarizes older messages in the background using an isolated engine within configured timeout bounds.
func (a *Agent) edgeCompact(ctx context.Context, r *run, history []*sessionsv1.Message) (bool, error) {
	settings := a.settings(r)
	instance, route, err := a.current(r)
	if err != nil {
		return false, err
	}
	if a.contexts == nil || a.transports.Holds(route) {
		return false, nil
	}
	kind, _ := a.contexts.Selected(settings)
	if kind.New == nil {
		return false, nil
	}
	env := a.contextEnv(ctx, r, settings, instance, route, a.helpers(r, settings, route))
	engine := kind.New()
	engine.Bind(env)
	engine.Start(env)
	defer engine.End(nil)
	idle, ceiling := edgeLimits(settings, a.summaryBudget(settings, env))
	done, err := a.compress(ctx, r, settings, env, engine, compressing{trigger: promptcache.Trigger, tokens: requestTokens(r.pricing(), nil,
		sent(history), nil), beside: true, idle: idle, ceiling: ceiling})
	if err != nil || !done.stored {
		return false, err
	}
	if held := a.contexts.Engine(env.Session); held != nil {
		held.Settled(contexts.Outcome{Stored: true, Size: r.pricing().sized(sent(done.after)), Elsewhere: true})
	}
	return true, nil
}

// edgeLimits computes the idle and total timeout limits for cache-edge compaction, expanding them to cover summaryBudget.
func edgeLimits(settings *config.Config, budget time.Duration) (time.Duration, time.Duration) {
	idle := max(settings.GetDuration(contextsconfig.IdleTimeout), 0)
	ceiling := settings.GetDuration(contextsconfig.TotalCeiling)
	if budget > 0 {
		ceiling = max(ceiling, budget)
		idle = max(idle, min(budget, ceiling))
	}
	if idle <= 0 {
		idle = ceiling
	}
	return idle, max(ceiling, idle)
}

// cacheHooks fires pre_auxiliary_call for a cache_warm keep-alive and returns a callback to fire post_auxiliary_call on completion.
func (a *Agent) cacheHooks(ctx context.Context, r *run, settings *config.Config, route provider.Route, attempt *provider.Sent, cap int) func(
	*provider.Response, error) {
	h := a.hooks
	if !h.Has(settings, hooks.PreAuxiliaryCall) && !h.Has(settings, hooks.PostAuxiliaryCall) {
		return func(*provider.Response, error) {}
	}
	var body map[string]any
	_ = json.Unmarshal(attempt.Body, &body)
	model, _ := body["model"].(string)
	model = cmp.Or(strings.TrimSpace(model), attempt.Route.Model, route.Model)
	var items []any
	for _, key := range [...]string{"messages", "input", "contents"} {
		if list, ok := body[key].([]any); ok {
			items = list
			break
		}
	}
	r.mu.Lock()
	platform := platformOf(r.known)
	r.mu.Unlock()
	started := time.Now()
	base := hooks.Auxiliary{Session: r.sessionID(), Platform: platform, Job: cacheWarmTask, ID: "cache-warm-" +
		strings.ReplaceAll(uuid.NewString(), "-", ""), Count: 1, Model: model, Provider: route.Provider, BaseURL: route.Shown(),
		Mode: string(route.Mode), Started: epoch(started), Messages: len(items), DataUse: hooks.TurnOf(ctx).DataUse}
	if h.Has(settings, hooks.PreAuxiliaryCall) {
		shown := make([]map[string]any, 0, len(items))
		chars := 0
		for _, item := range items {
			if text, err := json.Marshal(item); err == nil {
				chars += utf8.RuneCount(text)
			}
			if masked, ok := hooks.Sanitize(settings, item).(map[string]any); ok {
				shown = append(shown, masked)
			}
		}
		system, _ := body["system"].(string)
		if system == "" {
			system, _ = body["instructions"].(string)
		}
		tools, _ := body["tools"].([]any)
		h.Fire(ctx, settings, hooks.AuxRequest{Auxiliary: base, Sent: shown, System: system, Tools: len(tools), Tokens: chars / 4, Chars: chars,
			MaxTokens: &cap, Body: hooks.Sanitize(settings, map[string]any{"method": "POST", "body": body})})
	}
	return func(response *provider.Response, err error) {
		if !h.Has(settings, hooks.PostAuxiliaryCall) {
			return
		}
		ctx := context.WithoutCancel(ctx)
		ended := time.Now()
		event := hooks.AuxResponse{Auxiliary: base, Finished: epoch(ended), Duration: max(ended.Sub(started).Seconds(), 0)}
		switch {
		case err != nil:
			kind := hookFailure(err)
			event.Error, event.ErrorType = hooks.Optional(kind+": "+err.Error()), &kind
		case response != nil:
			event.Finish, event.Answering = hooks.Optional(response.FinishReason), hooks.Optional(cmp.Or(response.Model, model))
			event.Usage, event.Body = hooks.UsageOf(response.Usage), hooks.ResponseView(settings, model, response)
			event.Chars, event.ToolCalls = utf8.RuneCountInString(response.Message.GetText()), len(response.Message.GetToolCalls())
			if host := a.models.Host(); host != nil && response.Usage != nil {
				usage := *response.Usage
				pricing, cancel := context.WithTimeout(ctx, a.accountTimeout())
				priced := host.Cost(pricing, settings, route, usage.WithWriteTier(promptcache.RequestTier(attempt, a.transports.Ceiling(settings,
					route), usage.CacheWrite)))
				cancel()
				event.Cost = hooks.Priced(priced.USD, priced.Parts, priced.Status, priced.Source)
			}
		}
		h.Fire(ctx, settings, event)
	}
}

// hookFailure maps a keep-alive error to the auxiliary hook error type string.
func hookFailure(err error) string {
	failure, refused := errors.AsType[*provider.APIError](err)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "TimeoutError"
	case errors.Is(err, context.Canceled):
		return "CancelledError"
	case refused && failure.Kind == provider.ErrNetwork:
		return "ConnectionError"
	case refused:
		return "APIError"
	}
	return "Exception"
}
