package promptcache

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	promptcacheconfig "github.com/lotekrelay/icebath/v2/internal/promptcache/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

const (
	// realMisses is the consecutive same-upstream miss limit before disabling keep-alives, and anyMisses caps total consecutive misses.
	realMisses = 2
	anyMisses  = 3
	// partialShare is the minimum fraction of the stable prefix read back that classifies a miss as partial routing drift
	partialShare = 0.5
	// replayTimeout limits the duration of a single keep-alive replay request
	replayTimeout   = 60 * time.Second
	warmingDisabled = "prompt cache warming disabled for session: keep-alive missed"
	keepWarmOff     = "keep-alives disabled in settings"
	missedPrefix    = "cache refresh missed"
)

// run stores state for one armed keep-alive schedule.
type run struct {
	sent    *provider.Sent
	session string
	// witness is the prompt and route when armed, while calls and resets snapshot the chat counters.
	witness       Witness
	calls, resets int
	// cached and uncached estimate prefix and tail tokens, stable is the shared prefix token count, and marked records whether cache markers were used.
	cached, uncached, stable int64
	marked                   bool
	// until, life, and tier describe the cache entry, next is the scheduled send time, and refresh is the hard deadline.
	until         time.Time
	life          time.Duration
	tier          string
	next, refresh time.Time
	ticket        *ticket
	refreshing    bool
	cancelled     bool
	// budget tracks the current user turn's idle keep-alive quota, and idle enables warming after the turn ends.
	budget *budget
	idle   bool
	// toolWarms and toolSpent track keep-alives sent during tool execution or response generation, and inflightTool marks the current replay as wait-funded.
	toolWarms    int
	toolSpent    float64
	inflightTool bool
	// awaiting marks a run armed at request send, settled marks reply receipt, and renewed records the last keep-alive send time.
	awaiting, settled bool
	renewed           time.Time
	// upstream is the upstream identifier from the last cached reply
	upstream string
	// billed is the cost of the last keep-alive when priced is true
	billed float64
	priced bool
	// ceiling, local, and evicts store route parameters for clock folding.
	ceiling string
	local   bool
	evicts  time.Duration
}

// budget tracks idle keep-alive count and USD spend for one user message.
type budget struct {
	turn        int64
	used        int
	spent, last float64
	ended       bool
}

// Status describes the current state of a chat's prompt cache keep-alives.
type Status struct {
	State    string
	Reason   string
	Next     time.Time
	Warms    int
	Decision *Decision
}

// Arm schedules keep-alives for a completed request, opening a new idle budget when turn advances.
func (c *Chat) Arm(sent *provider.Sent, response *provider.Response, turn int64, pace Pace) {
	live := c.host.owner.Witness(c.id())
	now := time.Now()
	c.mu.Lock()
	if c.dropped {
		c.mu.Unlock()
		return
	}
	c.pace = pace
	c.clearRun()
	b := c.budget
	if b == nil || b.turn != turn {
		b = &budget{turn: turn}
		c.budget = b
		c.spent, c.compacted, c.offloaded, c.tried, c.triedMoved = nil, false, false, nil, false
	}
	if c.missed != nil && !c.disabled(live) {
		c.missed = nil
	}
	ended := ""
	switch {
	case c.disabled(live):
		ended = warmingDisabled
	case !keepWarm(c.settings()):
		ended = keepWarmOff
	case b.ended || b.used >= Budget:
		ended = "warm budget spent this turn"
	}
	if ended != "" {
		// Schedules the edge check at the time the first keep-alive would have fired.
		b.ended = true
		c.carry(live, now)
		c.stop(ended, false)
		c.mu.Unlock()
		return
	}
	c.spent = nil
	reason := c.refusal(sent)
	var window span
	if reason == "" {
		var warm bool
		window, warm = c.guaranteed(live, now)
		if _, delayed := Delay(window.life); !warm || !delayed {
			reason = "cache window not guaranteed warm"
		}
	}
	if reason != "" {
		c.stop(reason, false)
		c.mu.Unlock()
		return
	}
	session, marked, calls, resets, observed, ceiling := c.session, c.marked, c.calls, c.resets, b.last, c.ceilingOf(sent.Route)
	cfg := c.settings()
	c.mu.Unlock()

	window, rule, ok := learnedBy(c.host.routes.In(live.Profile), sent.Route, marked, window, now)
	if !ok {
		c.stopAs(calls, resets, "learned: "+rule, false)
		return
	}
	var cached, uncached int64
	if response != nil && response.Usage != nil {
		cached, uncached = response.Usage.CacheRead+response.Usage.CacheWrite, response.Usage.Input
	}
	if cached+uncached <= 0 {
		c.stopAs(calls, resets, "prompt size unavailable", false)
		return
	}
	output := c.host.cap(cfg, sent.Route)
	decision := c.host.decide(cfg, sent.Route, window.tier, marked, cached, uncached, 0, observed, output)
	copied := *sent
	r := &run{sent: &copied, session: session, witness: live, calls: calls, resets: resets, cached: cached, uncached: uncached,
		stable: stablePrefix(bodyOf(sent), c.host.image(cfg, sent.Route)), marked: marked, until: window.until, life: window.life,
		tier: window.tier, budget: b, idle: pace.Human(), upstream: response.Upstream, ceiling: ceiling, local: sent.Route.Local,
		evicts: c.host.evicts(cfg, sent.Route)}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dropped || c.calls != calls || c.resets != resets || c.run != nil {
		return
	}
	c.decision = &decision
	if decision.Action != warmAction {
		c.stop(decision.Reason(), false)
		return
	}
	c.arm(r, live, time.Now())
}

// ArmInFlight schedules keep-alives while an outgoing request is generating so long responses do not expire the prefix cache.
func (c *Chat) ArmInFlight(sent *provider.Sent, turn int64) {
	live := c.host.owner.Witness(c.id())
	now := time.Now()
	c.mu.Lock()
	if c.dropped {
		c.mu.Unlock()
		return
	}
	c.stop("new request in flight", true)
	c.calls++
	reason := c.refusal(sent)
	if reason == "" {
		if c.missed != nil && !c.disabled(live) {
			c.missed = nil
		}
		switch {
		case c.disabled(live):
			reason = warmingDisabled
		case !keepWarm(c.settings()):
			reason = keepWarmOff
		}
	}
	var window span
	if reason == "" {
		var ok bool
		window, ok = inFlightWindow(c.clock.window(live), sent, c.ceilingOf(sent.Route), now)
		if _, delayed := Delay(window.life); !ok || !delayed {
			reason = "no cache window to keep warm (no markers, nothing proven)"
		}
	}
	if reason != "" {
		c.stop(reason, true)
		c.mu.Unlock()
		return
	}
	session, marked, calls, resets, ceiling, cfg := c.session, c.marked, c.calls, c.resets, c.ceilingOf(sent.Route), c.settings()
	b := c.budget
	if b == nil || b.turn != turn {
		b = &budget{turn: turn}
	}
	c.mu.Unlock()

	window, rule, ok := learnedBy(c.host.routes.In(live.Profile), sent.Route, marked, window, now)
	if !ok {
		c.stopAs(calls, resets, "learned: "+rule, true)
		return
	}
	body, image := bodyOf(sent), c.host.image(cfg, sent.Route)
	cached, uncached := split(body, image)
	output := c.host.cap(cfg, sent.Route)
	decision := c.host.decide(cfg, sent.Route, window.tier, marked, cached, uncached, 0, 0, output)
	copied := *sent
	r := &run{sent: &copied, session: session, witness: live, calls: calls, resets: resets, cached: cached, uncached: uncached,
		stable: stablePrefix(body, image), marked: marked, until: window.until, life: window.life, tier: window.tier, budget: b, awaiting: true,
		ceiling: ceiling, local: sent.Route.Local, evicts: c.host.evicts(cfg, sent.Route)}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dropped || c.calls != calls || c.resets != resets || c.run != nil {
		return
	}
	c.decision = &decision
	if decision.Action != warmAction {
		c.stop(decision.Reason(), true)
		return
	}
	c.arm(r, live, time.Now())
}

// FoldReply updates the cache clock from a turn reply and returns the new Event and divergence kind.
func (c *Chat) FoldReply(f Fold) (*Event, string) {
	live := c.host.owner.Witness(c.id())
	c.mu.Lock()
	if r := c.run; r != nil && r.awaiting {
		if f.Sent != nil && r.renewed.After(f.Sent.At) && sameAttempt(f.Sent, r.sent) {
			moved := *f.Sent
			moved.At = r.renewed
			f.Sent = &moved
		}
		r.settled = true
	}
	event := c.clock.fold(f, live, nil, time.Now())
	kind, lesson := c.clock.diverged(f.Sent), c.clock.taught()
	c.moved = Moved(c.clock.window(live))
	c.plan()
	c.mu.Unlock()
	if lesson != nil {
		c.host.routes.Observe(*lesson)
	}
	return event, kind
}

// Unobserved records cache activity from an external runtime with an unobservable cache window.
func (c *Chat) Unobserved(usage provider.Usage, route provider.Route, reason string) *Event {
	live := c.host.owner.Witness(c.id())
	live.Route = RouteOf(route)
	c.mu.Lock()
	defer c.mu.Unlock()
	event := c.clock.unobserved(usage, live, reason, time.Now())
	c.moved = Moved(c.clock.window(live))
	c.plan()
	return event
}

// Restore initializes the chat clock once from persisted state or a fallback estimate.
func (c *Chat) Restore(clock *sessions.CacheClock, fallback Fallback) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clock.restore(clock, fallback, c.session)
	c.plan()
}

// Window returns the cache Window for live at now.
func (c *Chat) Window(now time.Time, live Witness) *Window {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.clock.window(live)
}

// Snapshot atomically returns the current cache Window and any in-flight keep-alive send timestamp.
func (c *Chat) Snapshot() (*Window, time.Time) {
	live := c.host.owner.Witness(c.id())
	c.mu.Lock()
	defer c.mu.Unlock()
	c.see(live)
	return c.clock.window(live), c.inFlight
}

// Disabled reports whether keep-alives are disabled due to misses on the current route.
func (c *Chat) Disabled() bool {
	live := c.host.owner.Witness(c.id())
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.disabled(live)
}

// Status returns the current keep-alive status and cost decision.
func (c *Chat) Status() Status {
	live := c.host.owner.Witness(c.id())
	c.mu.Lock()
	r := c.run
	if r == nil {
		status := Status{State: "inactive", Reason: c.inactive, Decision: c.decision}
		c.mu.Unlock()
		return status
	}
	if !c.current(r, live) {
		c.mu.Unlock()
		return Status{State: "inactive", Reason: "conversation context changed"}
	}
	status := Status{State: "scheduled", Next: r.next, Warms: r.budget.used + r.toolWarms}
	if r.refreshing {
		status.State = "refreshing"
	}
	paid, observed := c.quote(r)
	route, tier, marked, cached, uncached, cfg := r.sent.Route, r.tier, r.marked, r.cached, r.uncached, c.settings()
	c.mu.Unlock()
	decision := c.host.decide(cfg, route, tier, marked, cached, uncached, paid, observed, c.host.cap(cfg, route))
	status.Decision = &decision
	return status
}

// EndTurn stops keep-alives for non-interactive runs, preserves idle warming for human chats, and resets edge triggers.
func (c *Chat) EndTurn() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.run == nil || !c.run.idle {
		c.stop("agent run settled", true)
	}
	c.tried, c.triedCold, c.triedMoved = nil, time.Time{}, false
	c.plan()
}

// Cancel stops active keep-alives with reason.
func (c *Chat) Cancel(reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stop(reason, true)
}

// Tools updates whether tool calls are running so keep-alives charge wait cost instead of the idle budget.
func (c *Chat) Tools(running bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tools = running
}

// Reset clears miss streaks, budgets, edge latches, and adaptive tier upgrades for the session.
func (c *Chat) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resets++
	c.resetTier()
	c.stop("session reset", true)
	c.missed, c.streak = nil, [2]int{}
	c.host.missed.forget(c.session)
	c.budget, c.spent, c.compacted, c.offloaded = nil, nil, false, false
	c.tried, c.triedCold, c.triedMoved = nil, time.Time{}, false
	c.plan()
}

// refusal checks whether sent is eligible for keep-alives and records whether it uses cache markers.
func (c *Chat) refusal(sent *provider.Sent) string {
	switch {
	case sent == nil || len(sent.Body) == 0:
		return "request body unavailable for replay"
	case c.pace.Skip:
		return "parent agent manages prefix warming"
	case (*transport.Registry)(nil).CacheTime(c.settings(), nil, sent.Route) == "":
		return "prompt caching disabled"
	case markersOnly(sent.Mode) && !sent.Attempt.Marked:
		return "request has no cache markers"
	case sent.Attempt.Budget:
		return "request cannot be replayed safely (budget thinking)"
	}
	c.marked = sent.Attempt.Marked
	return ""
}

// markersOnly reports whether mode caches only explicitly marked content.
func markersOnly(mode provider.APIMode) bool {
	return mode == provider.ModeAnthropicMessages || mode == provider.ModeBedrockConverse
}

// arm activates r for the current keep-alive run and schedules its next refresh.
func (c *Chat) arm(r *run, live Witness, now time.Time) {
	c.run = r
	c.schedule(r, live, now)
	c.plan()
}

// clearRun detaches and cancels the active keep-alive run.
func (c *Chat) clearRun() *run {
	r := c.run
	c.run = nil
	if r != nil {
		r.cancelled = true
		c.host.drop(r.ticket)
		r.ticket = nil
	}
	return r
}

// stop cancels active keep-alives with reason, logging lifecycle stops at Debug when idle and Info on state changes.
func (c *Chat) stop(reason string, lifecycle bool) {
	r := c.clearRun()
	sent, paid := 0, 0.0
	if r != nil {
		sent, paid = r.budget.used+r.toolWarms, r.budget.spent
	}
	switch {
	case lifecycle && sent == 0:
		log.Debug().Str("session", c.session).Str("reason", reason).Msg("Prompt cache keep-alives ended")
	case reason != c.logged:
		log.Info().Str("session", c.session).Str("reason", reason).Int("refreshes", sent).Float64("spent_usd", paid).
			Msg("Prompt cache keep-alives stopped")
		c.logged = reason
	}
	c.inactive = reason
	c.plan()
}

// stopAs stops keep-alives if calls, resets, and run state have not changed since the decision began.
func (c *Chat) stopAs(calls, resets int, reason string, lifecycle bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.dropped && c.calls == calls && c.resets == resets && c.run == nil {
		c.stop(reason, lifecycle)
	}
}

// schedule queues the next keep-alive at 5/6 of TTL (with a hard deadline halfway through the remaining margin), or ends an exhausted idle budget.
func (c *Chat) schedule(r *run, live Witness, now time.Time) {
	margin := time.Duration(0)
	if delay, ok := Delay(r.life); ok {
		margin = r.life - delay
	}
	r.next = r.until.Add(-margin)
	if !r.until.After(now) {
		c.stop("cache entry already expired", false)
		return
	}
	r.refresh = r.next.Add(margin / 2)
	if !c.booked(r) && (r.budget.ended || r.budget.used >= Budget) {
		c.endBudget(r, "warm budget spent", r.next, live, now)
		return
	}
	r.ticket = c.host.at(r.next, func(ctx context.Context, _ *ticket) { c.refresh(ctx, r) })
	if r.ticket == nil {
		c.stop("agent closed", true)
	}
}

// endBudget marks the idle budget as exhausted and schedules the cache-edge check at due.
func (c *Chat) endBudget(r *run, reason string, due time.Time, live Witness, now time.Time) {
	r.budget.ended = true
	if c.run != r {
		current := c.run
		if current == nil || current.budget != r.budget {
			if current == nil && c.budget == r.budget {
				c.carry(live, now)
			}
			return
		}
		r = current
	}
	ended := &spent{due: due, life: r.life, witness: r.witness}
	c.stop(reason, false)
	c.spent = ended
	c.plan()
}

// carry records an ended budget timestamp from the current clock window for edge scheduling.
func (c *Chat) carry(live Witness, now time.Time) {
	window, ok := c.guaranteed(live, now)
	if !ok {
		return
	}
	delay, ok := Delay(window.life)
	if !ok {
		return
	}
	c.spent = &spent{due: window.until.Add(-(window.life - delay)), life: window.life, witness: live}
	c.plan()
}

// refresh executes a scheduled keep-alive replay on a host goroutine.
func (c *Chat) refresh(ctx context.Context, r *run) {
	c.mu.Lock()
	if c.run != r || r.cancelled || c.dropped {
		c.mu.Unlock()
		return
	}
	r.ticket = nil
	session, route, tier, marked, cached, uncached, cfg := c.session, r.sent.Route, r.tier, r.marked, r.cached, r.uncached, c.settings()
	paid, observed := c.quote(r)
	c.mu.Unlock()
	host := c.host
	live := host.owner.Witness(session)
	output := host.cap(cfg, route)
	decision := host.decide(cfg, route, tier, marked, cached, uncached, paid, observed, output)
	now := time.Now()
	c.mu.Lock()
	c.decision = &decision
	if decision.Action != warmAction {
		if decision.Available && !decision.Within && !c.booked(r) {
			// Idle budget cost limit reached, so schedule the edge check at r.next.
			if c.run == r {
				c.endBudget(r, decision.Reason(), r.next, live, now)
			}
		} else if c.run == r {
			c.stop(decision.Reason(), false)
		}
		c.mu.Unlock()
		return
	}
	reserved, ok := c.admit(r, decision, live, now)
	if !ok {
		c.mu.Unlock()
		return
	}
	sentAt := time.Now()
	c.inFlight = sentAt
	c.mu.Unlock()

	replay, cancel := context.WithTimeout(ctx, replayTimeout)
	replay = context.WithValue(replay, admission{}, func() bool { return c.admitted(r) })
	response, served, err := host.owner.Replay(replay, r.session, r.sent, output)
	cancel()
	if err != nil {
		c.mu.Lock()
		r.refreshing = false
		c.inFlight = time.Time{}
		if errors.Is(err, transport.ErrUnbounded) || errors.Is(err, ErrHeld) {
			// Unsent replays incur no cost, so refund the reservation.
			c.unreserve(r, reserved)
		}
		if c.run == r {
			c.stop("warm request failed: "+failed(err), false)
		}
		session, dropped := c.session, c.dropped
		c.mu.Unlock()
		log.Info().Err(err).Str("session", r.session).Msg("Prompt cache keep-alive failed")
		if !dropped {
			host.owner.Changed(session)
		}
		return
	}
	live = host.owner.Witness(c.id())
	miss := c.record(r, response, served, decision, sentAt, reserved, live)
	c.mu.Lock()
	session, dropped := c.session, c.dropped
	window, _ := c.guaranteed(live, time.Now())
	c.mu.Unlock()
	if !dropped {
		host.owner.Changed(session)
	}
	// Read the learned route rule from disk outside the chat lock.
	rule := host.routes.In(live.Profile).WarmingRule(r.sent.Route, r.marked, window.life, time.Now())
	c.mu.Lock()
	defer c.mu.Unlock()
	c.settle(r, response, miss, sentAt, live, rule)
}

// admit validates the run under c.mu, checks wait or idle budget limits, and reserves the estimated refresh cost.
func (c *Chat) admit(r *run, d Decision, live Witness, now time.Time) (float64, bool) {
	if !c.maySend(r, live, now) {
		return 0, false
	}
	b := r.budget
	r.inflightTool = c.booked(r)
	if r.inflightTool {
		if r.toolSpent+d.Warm > d.Miss {
			c.stop("tool-wait refreshes would cost more than the cache write they prevent", false)
			return 0, false
		}
		r.toolWarms++
		r.toolSpent += d.Warm
	} else {
		if b.ended || b.used >= Budget {
			c.endBudget(r, "warm budget spent", r.next, live, now)
			return 0, false
		}
		if b.spent+d.Warm > d.Miss {
			c.endBudget(r, "refreshes would cost more than the cache write they prevent", r.next, live, now)
			return 0, false
		}
		b.used++
		b.spent += d.Warm
	}
	r.refreshing = true
	return d.Warm, true
}

// maySend checks whether r is still active, current, within its deadline, and enabled, stopping r on failure.
func (c *Chat) maySend(r *run, live Witness, now time.Time) bool {
	if c.run != r || r.cancelled {
		return false
	}
	reason := c.stale(r, live)
	if reason == "" && now.After(r.refresh) {
		reason = "cache refresh deadline missed"
	}
	if reason == "" && c.disabled(live) {
		reason = warmingDisabled
	}
	if reason == "" && !keepWarm(c.settings()) {
		c.endBudget(r, keepWarmOff, r.next, live, now)
		return false
	}
	if reason != "" {
		c.stop(reason, false)
		return false
	}
	return true
}

// ErrHeld is returned or wrapped by Owner.Replay when a keep-alive is suppressed before transmission.
var ErrHeld = errors.New("prompt cache keep-alive suppressed before sending")

// admission is the context key for checking whether an in-flight keep-alive run is still valid.
type admission struct{}

// Admitted reports whether an in-flight keep-alive context is still valid for auth renewal or retry.
func Admitted(ctx context.Context) bool {
	admitted, _ := ctx.Value(admission{}).(func() bool)
	return admitted == nil || admitted()
}

// admitted checks whether r is still eligible to send.
func (c *Chat) admitted(r *run) bool {
	live := c.host.owner.Witness(c.id())
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.dropped && c.maySend(r, live, time.Now())
}

// failed maps a keep-alive error to a concise, sanitized reason string.
func failed(err error) string {
	failure, refused := errors.AsType[*provider.APIError](err)
	switch {
	case errors.Is(err, transport.ErrUnbounded):
		return "client cannot bound replay output tokens"
	case errors.Is(err, ErrHeld):
		return "suppressed by session owner"
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case refused && failure.Reason != "":
		return string(failure.Reason)
	case refused && failure.Kind != "":
		return string(failure.Kind)
	case refused && failure.StatusCode != 0:
		return "status " + strconv.Itoa(failure.StatusCode)
	}
	return "request error"
}

// record updates the clock, accounts usage via Owner.Account, reconciles reserved cost, and returns a stop/miss reason if warming should not continue.
func (c *Chat) record(r *run, response *provider.Response, route provider.Route, decision Decision, sentAt time.Time, reserved float64,
	live Witness) string {
	c.mu.Lock()
	r.refreshing = false
	if response == nil || response.Usage == nil {
		c.inFlight = time.Time{}
		c.mu.Unlock()
		return "cache refresh missing usage"
	}
	usage := *response.Usage
	event, lesson := c.foldKeepAlive(r, usage, route, response.Upstream, sentAt, live)
	c.inFlight = time.Time{}
	current, until := r.resets == c.resets, r.until
	c.mu.Unlock()
	if lesson != nil {
		c.host.routes.Observe(*lesson)
	}
	amount, known := 0.0, false
	if current {
		amount, known = c.host.owner.Account(r.session, route, usage, RequestTier(r.sent, r.ceiling, usage.CacheWrite), event)
	}
	c.mu.Lock()
	if known {
		if r.inflightTool {
			r.toolSpent += amount - reserved
		} else {
			r.budget.spent += amount - reserved
		}
		r.budget.last = amount
		r.billed, r.priced = amount, true
	}
	warms := r.budget.used + r.toolWarms
	c.mu.Unlock()
	cost := "?"
	if known {
		cost = fmt.Sprintf("$%.4f", amount)
	}
	log.Info().Str("session", r.session).Int("refresh", warms).Int64("read", usage.CacheRead).Int64("write", usage.CacheWrite).
		Str("cost", cost).Float64("savings_usd", decision.Expected).Time("warm_until", until).Msg("Prompt cache keep-alive sent")
	// Marks a reply as missed when zero cached tokens were read or more tokens were written than read.
	if usage.CacheRead <= 0 || usage.CacheWrite > usage.CacheRead {
		return fmt.Sprintf("%s (read=%d, write=%d, cost=%s)", missedPrefix, usage.CacheRead, usage.CacheWrite, cost)
	}
	if !known {
		return "cache refresh cost unavailable"
	}
	return ""
}

// foldKeepAlive updates the clock with a keep-alive reply using its arm-time witness and returns any route observation.
func (c *Chat) foldKeepAlive(r *run, usage provider.Usage, route provider.Route, upstream string, sentAt time.Time, live Witness) (*Event,
	*Observation) {
	if c.dropped {
		return nil, nil
	}
	if r.settled {
		if live != r.witness || c.clock.event != nil && c.clock.event.Sent.After(sentAt) {
			return nil, nil
		}
	} else if c.run != r || c.stale(r, live) != "" {
		return nil, nil
	}
	sent := *r.sent
	sent.At = sentAt
	witness := r.witness
	event := c.clock.fold(Fold{Usage: usage, Route: route, Sent: &sent, Witness: &witness, Upstream: upstream, Ceiling: r.ceiling,
		Local: r.local, Evicts: r.evicts, Replay: true}, live, nil, time.Now())
	if event != nil && r.awaiting && !r.settled {
		r.renewed = sentAt
	}
	c.plan()
	return event, c.clock.taught()
}

// settle processes a keep-alive reply, stopping on hard errors, disabling after repeated misses, or scheduling the next refresh.
func (c *Chat) settle(r *run, response *provider.Response, miss string, sentAt time.Time, live Witness, rule string) {
	now := time.Now()
	if miss != "" && !strings.HasPrefix(miss, missedPrefix) {
		if c.run == r {
			c.stop(miss, false)
		}
		return
	}
	if miss != "" && c.missEnds(r, response.Usage.CacheRead, response.Upstream) {
		c.disable(r)
		if window, ok := c.guaranteed(live, now); ok {
			r.until, r.life, r.tier = window.until, window.life, window.tier
		}
		c.endBudget(r, miss, now, live, now)
		return
	}
	if miss == "" {
		c.streak = [2]int{}
	} else {
		c.uncharge(r)
	}
	if c.run != r {
		return
	}
	if reason := c.stale(r, live); reason != "" {
		c.stop(reason, false)
		return
	}
	window, ok := c.guaranteed(live, now)
	if ok && rule != "" {
		life, fine := RuleLife(rule)
		if !fine {
			c.endBudget(r, "learned: "+rule, r.next, live, now)
			return
		}
		life = min(life, window.life)
		window = span{until: window.until.Add(-(window.life - life)), life: life, tier: window.tier}
	}
	if miss != "" {
		// After a survivable miss, anchor the new cache entry at sentAt using the learned lifetime.
		life := r.life
		if ok {
			life = window.life
		}
		until := sentAt.Add(life)
		if ok && window.until.After(until) {
			until = window.until
		}
		window, ok = span{until: until, life: life, tier: cmp.Or(window.tier, r.tier)}, true
	}
	if !ok {
		c.stop("cache window not guaranteed warm", false)
		return
	}
	r.until, r.life, r.tier = window.until, window.life, window.tier
	c.schedule(r, live, now)
}

// missEnds updates the miss streak and reports whether keep-alives should be disabled for the session.
func (c *Chat) missEnds(r *run, read int64, upstream string) bool {
	switched := r.upstream != "" && upstream != "" && r.upstream != upstream
	r.upstream = cmp.Or(upstream, r.upstream)
	floor := float64(r.stable) * partialShare
	partial := floor > 0 && floor <= float64(read)
	kind := "nothing read"
	switch {
	case switched:
		kind = "upstream switch"
	case partial:
		kind = "partial read"
	default:
		c.streak[0]++
	}
	c.streak[1]++
	log.Info().Str("session", r.session).Str("kind", kind).Int("real_in_a_row", c.streak[0]).Msg("Prompt cache keep-alive missed")
	return c.streak[0] >= realMisses || c.streak[1] >= anyMisses
}

// uncharge refunds a survivable miss from the spend limit since it already paid for the rewrite.
func (c *Chat) uncharge(r *run) {
	amount := 0.0
	if r.priced {
		amount = r.billed
	}
	r.billed, r.priced = 0, false
	if r.inflightTool {
		r.toolSpent -= amount
	} else {
		r.budget.spent -= amount
	}
	r.budget.last = 0
}

// unreserve refunds a reservation for a keep-alive that was not sent.
func (c *Chat) unreserve(r *run, reserved float64) {
	if r.inflightTool {
		r.toolWarms--
		r.toolSpent -= reserved
		return
	}
	r.budget.used--
	r.budget.spent -= reserved
}

// disable disables keep-alives for the session on the run's route and records it on the host.
func (c *Chat) disable(r *run) {
	if r.resets != c.resets {
		return
	}
	route := r.witness.Route
	c.missed = &route
	c.host.missed.put(r.session, route)
	log.Info().Str("session", r.session).Msg("Prompt cache keep-alives disabled for session after misses")
}

// disabled reports whether keep-alives were disabled due to misses on live.Route.
func (c *Chat) disabled(live Witness) bool {
	return c.missed != nil && *c.missed == live.Route
}

// current reports whether r matches the latest request, reset generation, and live route.
func (c *Chat) current(r *run, live Witness) bool {
	return r.calls == c.calls && r.resets == c.resets && r.witness.Route == live.Route
}

// stale returns a reason if r no longer matches the live session context, or empty if valid.
func (c *Chat) stale(r *run, live Witness) string {
	if !c.current(r, live) || live != r.witness {
		return "conversation context changed"
	}
	return ""
}

// booked reports whether the keep-alive is charged to wait budget (in-flight request or running tools) rather than idle budget.
func (c *Chat) booked(r *run) bool {
	return r.awaiting || c.tools
}

// quote returns the cumulative spend for the active budget (wait or idle) and the last observed refresh cost.
func (c *Chat) quote(r *run) (float64, float64) {
	if c.booked(r) {
		return r.toolSpent, r.budget.last
	}
	return r.budget.spent, r.budget.last
}

// guaranteed returns the currently guaranteed warm cache span for live.
func (c *Chat) guaranteed(live Witness, now time.Time) (span, bool) {
	w := c.clock.window(live)
	if !Warm(w, now) {
		return span{}, false
	}
	life := TierLife(w.Tier)
	if life == 0 {
		return span{}, false
	}
	return span{until: w.Guaranteed, life: life, tier: w.Tier}, true
}

// ceilingOf returns the maximum cache tier supported by route from the latest event or transport configuration.
func (c *Chat) ceilingOf(route provider.Route) string {
	if e := c.clock.event; e != nil && e.Destination == RouteOf(route) {
		return e.Ceiling
	}
	return (*transport.Registry)(nil).Ceiling(c.settings(), route)
}

// settings returns the session config override or the host config. Callers must hold c.mu.
func (c *Chat) settings() *config.Config {
	if c.cfg != nil {
		return c.cfg
	}
	return c.host.cfg
}

// Use assigns session-specific settings for keep-alive configuration and pricing.
func (c *Chat) Use(settings *config.Config) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cfg = settings
}

// sameAttempt reports whether a and b represent the same sent request attempt.
func sameAttempt(a, b *provider.Sent) bool {
	return a != nil && b != nil && a.At.Equal(b.At) && a.URL == b.URL && bytes.Equal(a.Body, b.Body)
}

// keepWarm reports whether keep-alives are enabled in cfg.
func keepWarm(cfg *config.Config) bool {
	return cfg == nil || cfg.GetBool(promptcacheconfig.KeepWarm)
}

// cap returns the minimum output token limit for keep-alive replays on route.
func (h *Host) cap(cfg *config.Config, route provider.Route) int {
	return max(1, transport.Know(h.ctx, h.knower, cfg, route, "").Facts.MinOutput)
}

// image returns the per-image token cost for route under cfg.
func (h *Host) image(cfg *config.Config, route provider.Route) int {
	return transport.ImagePrice(h.knower, cfg, route)
}

// evicts returns the idle model eviction duration for route, or 0 if not configured.
func (h *Host) evicts(cfg *config.Config, route provider.Route) time.Duration {
	if spec := h.models.Spec(route); spec.Evicts != nil {
		return spec.Evicts(cfg, route)
	}
	return 0
}

// learned adjusts window using the host's route store, returning false if warming is ineffective.
func (h *Host) learned(route provider.Route, marked bool, window span, now time.Time) (span, string, bool) {
	return learnedBy(h.routes, route, marked, window, now)
}

// learnedBy adjusts window using routes, shortening TTL to any learned route lifetime or disabling warming.
func learnedBy(routes *Routes, route provider.Route, marked bool, window span, now time.Time) (span, string, bool) {
	rule := routes.WarmingRule(route, marked, window.life, now)
	if rule == "" {
		return window, "", true
	}
	life, ok := RuleLife(rule)
	if !ok {
		return span{}, rule, false
	}
	life = min(life, window.life)
	return span{until: window.until.Add(-(window.life - life)), life: life, tier: window.tier}, rule, true
}

// decide evaluates keep-alive economics against the prevented cache write and verifies cost estimator coverage.
func (h *Host) decide(cfg *config.Config, route provider.Route, tier string, marked bool, cached, uncached int64, paid, observed float64,
	output int) Decision {
	price, ok := h.models.ShownPrice(cfg, route)
	if !ok {
		price = provider.Price{}
	}
	if TierLife(tier) >= time.Hour {
		price = longWrites(price)
	}
	decision := Evaluate(price, cached, uncached, paid, observed, int64(output))
	if decision.Action == warmAction && !h.priced(cfg, route, tier, marked, cached, uncached, output) {
		decision.Available, decision.Action = false, stopAction
	}
	return decision
}

// priced reports whether the model cost estimator can price both a keep-alive hit and the prevented cache miss.
func (h *Host) priced(cfg *config.Config, route provider.Route, tier string, marked bool, cached, uncached int64, output int) bool {
	refresh := provider.Usage{Input: uncached, Output: int64(output), CacheRead: cached}
	miss := provider.Usage{Input: uncached, Output: int64(output), CacheWrite: cached}.WithWriteTier(tier)
	if !marked {
		miss = provider.Usage{Input: uncached + cached, Output: int64(output)}
	}
	return h.models.Cost(h.ctx, cfg, route, refresh).USD != nil && h.models.Cost(h.ctx, cfg, route, miss).USD != nil
}

// longWrites applies the >=1h cache write rate (CacheWriteLong or 2x Input) to price and its Above tier.
func longWrites(price provider.Price) provider.Price {
	long := price.CacheWriteLong
	if long == "" && strings.TrimSpace(price.Input) != "" {
		long = strconv.FormatFloat(2*decimal(price.Input), 'f', -1, 64)
	}
	price.CacheWrite = cmp.Or(long, price.CacheWrite)
	if price.Above != nil {
		above := longWrites(*price.Above)
		price.Above = &above
	}
	return price
}
