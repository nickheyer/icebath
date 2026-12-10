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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/promptcache"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
	"github.com/nickheyer/icebath/v2/internal/transport"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The task a keep-alive of a session's prompt cache is counted and reported under
const cacheWarmTask = "cache_warm"

// Longest the booking of a keep-alive's usage may take, its price looked up and its counters stored, whatever stopped the session
var accountWait = 10 * time.Second

var (
	// A keep-alive for a session this process no longer runs
	errCacheReleased = errors.New("The session is no longer open here, so its prompt cache isn't kept warm.")
	// A keep-alive whose session's route left the one its request was sent on, such as after a credential renewal moved it
	errCacheMoved = errors.New("The renewed credential moved the route off the cached prefix, so the prompt cache isn't kept warm.")
)

// cacheOwner is the agent as the owner of its sessions' prompt caches: it sends a keep-alive on the session's live route, books its usage,
// names the session's prompt and route, runs a cache edge action and publishes the session's state. The host calls it on its own
// goroutines and never under a chat's lock
type cacheOwner struct{ a *Agent }

// Replay sends the keep-alive again on the session's route as a request sent now would carry it, its credential renewed when due, between
// the auxiliary hooks of the cache_warm task. A route that left the one the request was armed on is refused, and transport.ErrUnbounded
// comes back as the transport gave it, so the host gives back what it reserved
func (o cacheOwner) Replay(ctx context.Context, session string, sent *provider.Sent, cap int) (*provider.Response, provider.Route, error) {
	a := o.a
	r := a.here(session)
	if r == nil {
		return nil, provider.Route{}, errors.Join(promptcache.ErrHeld, errCacheReleased)
	}
	// A stopped turn holds its keep-alives back, as upstream's interrupt makes the run no longer current
	r.mu.Lock()
	refused := r.cacheRefused()
	r.mu.Unlock()
	if refused != "" {
		return nil, provider.Route{}, promptcache.ErrHeld
	}
	// Only the process that runs the session keeps its prompt cache warm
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
	// A refused sign-in is renewed and the keep-alive sent again only while its run still admits it, asked before and after the renewal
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
	// The keep-alive sends again what one of the run's requests sent, so it carries the data use limits of what those requests carried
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

// Account books a keep-alive's usage in the session's counters under the cache_warm task, beside the turns' own counters and never in them,
// priced at the tier its writes went to, with the clock event it folded, nil for one that changed nothing. It returns what it was billed
// and whether the price is known
func (o cacheOwner) Account(session string, route provider.Route, usage provider.Usage, tier string, event *promptcache.Event) (float64, bool) {
	a := o.a
	ctx, cancel := context.WithTimeout(context.WithoutCancel(a.ctx), accountWait)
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

// Witness names the prompt and route of the session's next request: its context generation as the store counts it, StorageUnavailable when
// the store can't be read, the compressions its engine counted here, and the session's own route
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

// Act is the moment a cache edge opens. The host can't read the size of the session's context, so the agent claims the edge itself with it
// and runs the action the claim returns. A session whose turn runs is left alone: the turn's end offers the edge again
func (o cacheOwner) Act(session, _ string) {
	a := o.a
	r := a.here(session)
	if r == nil {
		return
	}
	// A session another process runs is that process's to compact or offload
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

// Changed publishes the session's state, whose prompt cache a keep-alive moved
func (o cacheOwner) Changed(session string) {
	if r := o.a.here(session); r != nil {
		o.a.changed(r)
	}
}

// Diverged is where a reply's request stopped extending the request answered before it: none while it extended it, unknown with none to
// compare with, truncated when it was shorter, and otherwise the kind of the first piece it no longer carried, such as tools or user
type Diverged struct {
	Profile, Piece string
}

// Hands over what hears where each reply's request stopped extending the one answered before it, such as what measures the agent
func (a *Agent) Diverging(tell func(Diverged)) {
	a.diverging.Store(&tell)
}

// cacheChat returns the prompt cache of the run's session, its stored clock restored the first time the run takes it, nil for an agent
// with no prompt caches. The caller holds no lock of the run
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

// restoreClock gives the chat the session's stored clock, or with none the window the session's route assumes from its newest reply. A
// store that can't be read restores nothing, and the next taker tries again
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
	// A model whose provider refused the longer lifetime is cached for the shorter one, as its requests are
	if _, refused := a.facts(a.ctx, settings, route).Remedy(transport.FieldCacheTTL); refused && tier != "" {
		tier = transportconfig.CacheShort
	}
	chat.Restore(clock, promptcache.Fallback{Route: promptcache.RouteOf(route), Marked: marked, Tier: tier,
		Ceiling: a.transports.Ceiling(settings, route)})
	r.mu.Lock()
	r.restoredClock = session
	r.mu.Unlock()
}

// cacheReply folds a reply of the session's turn into its prompt cache clock, keeps the event for the reply's usage, tells where the request
// stopped extending the one answered before it, and arms keep-alives for the request. A route whose runtime builds its own requests only
// marks the cache moved. The caller holds no lock of the run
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

// cacheRefused returns why no request of the session's turn is kept warm now, r.mu held, empty while one is: a mixture's acting model
// answers it, whose cache no keep-alive of the session's route reaches, or something stopped the turn
func (r *run) cacheRefused() string {
	switch {
	case r.mix != nil:
		return "mixture of agents"
	case r.halt != "":
		return "turn interrupted"
	}
	return ""
}

// cacheTier returns the prompt cache lifetime the session's requests ask for under the automatic duration, empty for the transport's own
// rule
func (a *Agent) cacheTier(r *run) string {
	if chat := a.cacheChat(r); chat != nil {
		return chat.Tier()
	}
	return ""
}

// sending returns what a request of the session's turn tells as each attempt goes out on the route: the attempt is kept warm while its
// reply generates. nil on a route whose runtime builds its own requests, and for an agent with no prompt caches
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
			// The request going out ends the keep-alives armed before it all the same
			chat.Cancel(refused)
			return
		}
		chat.ArmInFlight(&sent, turn)
	}
}

// cacheTurnStart is the start of a turn of the session: the turn holds the cache edge off until it ends, the chat asks for the lifetime the
// session's source picks, and a person's chat on the shorter lifetime moves to the longer one when it paused past its entry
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

// cacheTurnEnd is the end of a turn of the session, however it ended: the cache edge is free again before the chat hears the end, so an
// edge the end offers again is not skipped, and a turn something stopped ends its keep-alives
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

// cacheTools tells the session's prompt cache that a batch of tool calls started or ended, so keep-alives meanwhile draw on the turn's wait
func (a *Agent) cacheTools(r *run, running bool) {
	if chat := a.cacheChat(r); chat != nil {
		chat.Tools(running)
	}
}

// cacheRelease is the release of the session's run while its conversation goes on: the cache edge due at the release, compaction first and
// at once, then the offload of a cold cache, runs in the background, and the chat is let go once it ran. A session that ended or is gone
// lets its chat go at once. The chat stays for a run of the session made again meanwhile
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

// cacheDrop lets the session's prompt cache go with no edge action, for a run released as its conversation ends
func (a *Agent) cacheDrop(r *run) {
	if session := r.sessionID(); a.cache != nil && session != "" && a.here(session) == nil {
		a.cache.Drop(session)
	}
}

// cacheCarry moves the prompt cache of a session to the session a compaction continued it in
func (a *Agent) cacheCarry(previous, next string) {
	if a.cache != nil {
		a.cache.Carry(previous, next)
	}
}

// cacheCold reports whether a rewrite of the session's history breaks no prompt cache: its route changed, or its proven or declared window
// is past its end and no keep-alive awaits its reply
func (a *Agent) cacheCold(r *run) bool {
	chat := a.cacheChat(r)
	return chat != nil && promptcache.IsCold(chat, time.Now())
}

// Whether the session's route changed since the newest reply that read or wrote the provider's cache (upstream cache_window reason
// route_changed), which the offload before a request reads
func (a *Agent) cacheMoved(r *run) bool {
	chat := a.cacheChat(r)
	if chat == nil {
		return false
	}
	window, _ := chat.Snapshot()
	return promptcache.Moved(window)
}

// promptCacheState returns the session's prompt cache as its state shows it, nil for a session that never touched a cache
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

// contextLine returns the prompt cache line of /context: until when the session's cache is warm, maybe warm or expired, with the tier still
// pending, the rule learned of its route and keep-alives stopped after misses. Empty for a session that never touched a cache
func (a *Agent) contextLine(r *run) string {
	shown := a.cacheShown(r)
	if shown.window == nil {
		return ""
	}
	return promptcache.Line(shown.window, promptcache.LineExtras{Pending: shown.pending, Learned: a.learnedRule(r, shown.window),
		WarmingOff: shown.off}, time.Now())
}

// usageLine returns the prompt cache line of /usage: live and for how long, or cold. Empty while nothing is known
func (a *Agent) usageLine(r *run) string {
	shown := a.cacheShown(r)
	until, state := promptcache.WarmUntil(shown.window, shown.inFlight)
	return promptcache.UsageLine(until, state, time.Now())
}

// The prompt cache of a session as its state and lines show it: the window of its next request, nil for a session that never touched a
// cache, the send time of a keep-alive still waiting for its reply, the lifetime still pending its move to 1h, and keep-alives off after
// they missed
type cacheShown struct {
	window       *promptcache.Window
	inFlight     time.Time
	pending, off bool
}

// cacheShown reads the session's prompt cache: from its chat while this process runs the session, otherwise from its stored clock against
// its saved route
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

// learnedRule returns the one word the route store learned of how the session's route caches, against the tier of the window: no-cache,
// write-on-hit or short-lived, empty for nothing learned
func (a *Agent) learnedRule(r *run, w *promptcache.Window) string {
	if a.cache == nil || w == nil {
		return ""
	}
	route := a.cacheRoute(r)
	if route.Model == "" {
		return ""
	}
	explicit := a.transports.CachesPrompts(a.ctx, a.models.Host(), a.settings(r), route, a.cachePace(r).Source)
	return promptcache.DisplayRule(a.cache.Routes().In(r.profileName()).Rule(route, explicit, promptcache.Tiers[w.Tier], time.Now()))
}

// cacheRoute returns the session's own route as its prompt cache is keyed by it: the one /model and a fallback leave it on, never the
// acting route of a mixture or the voice mode model a turn takes
func (a *Agent) cacheRoute(r *run) provider.Route {
	route, _ := a.ownBy(r, a.viewing(r))
	return route
}

// cachePace returns who paces the session, as its prompt cache reads it: a subagent, a background task of /bg, a fork an extension started,
// which shares the prefix its parent keeps warm, a run of one message nobody comes back to, and the session's source
func (a *Agent) cachePace(r *run) promptcache.Pace {
	finite := r.finite.Load()
	r.mu.Lock()
	defer r.mu.Unlock()
	return promptcache.Pace{Delegate: r.child != nil || r.delegated, Side: r.known.GetSource() == backgroundSource, Skip: r.forkTag != "",
		Finite: finite || r.oneshot, Source: surfaceOf(r.known)}
}

// cacheSize returns what the cache edge reads of the session's context, from its context engine: whether compression is on, whether a
// runtime keeps the context itself, the trigger, the provider's count of the newest request, the rough size of the session now and what
// its last compaction left, with the growth past that a new compaction needs, and why the compressor holds compaction off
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
		// An engine that made no compaction here takes the size the newest one left from the transcript: the messages through its summary,
		// and the tail a compaction keeps whole after it
		for i := len(shown) - 1; i >= 0; i-- {
			if contexts.IsSummary(shown[i]) {
				size.Baseline = requestTokens(p, nil, shown[:i+1], nil) + status.Floor
				break
			}
		}
	}
	return size
}

// cacheEdge runs the action the cache edge claimed for the idle session: the compaction beside the session's own work, or the offload of
// its old tool output while its cache is certainly cold. A session too short to summarize is left as it is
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
	// A turn that started while the history was read is left alone, as upstream's claimed job checks again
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
			log.Warn().Str("session", session).Err(err).Msg("The compaction before the session's prompt cache expired failed")
		}
	case promptcache.Offload:
		if a.cacheCold(r) {
			if stored, err = a.offloadCold(ctx, r, a.settings(r)); err != nil {
				log.Debug().Str("session", session).Err(err).Msg("The offload of the idle session's history could not read the session")
			}
		}
	}
	// The compaction and the offload each told the windows of the context they left
	if stored {
		log.Info().Str("session", session).Str("action", action).Msg("The idle session's history was shortened at its prompt cache's edge")
	}
}

// edgeCompact summarizes the session's older messages beside its own work, on an engine of its own, under the trigger of the cache edge and
// within the limits of the compression settings. Whether it stored a summary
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

// edgeLimits returns how long a compaction at the cache edge may go without headway and in all: the compression settings' stall and time
// limits, stretched to the time a summary call of the session's engine may take, the time limit alone where no stall limit is set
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

// cacheHooks fires pre_auxiliary_call for a keep-alive about to go out on the route, under the cache_warm task, and returns what fires
// post_auxiliary_call once it answered or failed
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
				pricing, cancel := context.WithTimeout(ctx, accountWait)
				priced := host.Cost(pricing, settings, route, usage.WithWriteTier(promptcache.RequestTier(attempt, a.transports.Ceiling(settings,
					route), usage.CacheWrite)))
				cancel()
				event.Cost = hooks.Priced(priced.USD, priced.Parts, priced.Status, priced.Source)
			}
		}
		h.Fire(ctx, settings, event)
	}
}

// The kind of a keep-alive's failure as the auxiliary hooks name it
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
