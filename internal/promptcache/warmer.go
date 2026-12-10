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

	"github.com/nickheyer/icebath/v2/internal/config"
	promptcacheconfig "github.com/nickheyer/icebath/v2/internal/promptcache/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

const (
	// realMisses is how many real misses in a row, nothing read back from the same upstream, end keep-alives for the session: the first is
	// sent again, since one stray miss is routing noise more often than a cache that dies early. anyMisses in a row of any kind end them too
	realMisses = 2
	anyMisses  = 3
	// partialShare is the share of the stable prefix a miss still read back that shows the route's cache alive, served by another upstream
	partialShare = 0.5
	// replayTimeout bounds one keep-alive's round trip
	replayTimeout   = 60 * time.Second
	warmingDisabled = "prompt cache warming disabled for session: keep-alive missed"
	keepWarmOff     = "keep-alives are off in settings"
	missedPrefix    = "cache refresh missed"
)

// run is one armed keep-alive: the request it sends again, the entry it keeps alive and what its keep-alives cost
type run struct {
	sent    *provider.Sent
	session string
	// witness is the prompt and route the run was armed on, and calls and resets the chat's counts then
	witness       Witness
	calls, resets int
	// cached and uncached split the prompt into the tokens its cache holds and the ones billed as input on every replay, stable is the
	// rough size of the prefix every request of the session shares, and marked reports cache markers
	cached, uncached, stable int64
	marked                   bool
	// until, life and tier are the entry's guaranteed end, its lifetime and the tier it was written for; next is when the keep-alive goes
	// and refresh the latest it may still go
	until         time.Time
	life          time.Duration
	tier          string
	next, refresh time.Time
	ticket        *ticket
	refreshing    bool
	cancelled     bool
	// budget is the user message's budget the run draws on while no tool runs and no reply is awaited; idle reports a run that keeps
	// warming after its turn ends
	budget *budget
	idle   bool
	// toolWarms and toolSpent are the keep-alives sent, and their cost, while tools ran or the reply was awaited; inflightTool reports the
	// keep-alive on the wire booked so
	toolWarms    int
	toolSpent    float64
	inflightTool bool
	// awaiting reports a run armed as its request went out, settled that request's reply folded, and renewed the send time a keep-alive
	// moved that request's entry on to
	awaiting, settled bool
	renewed           time.Time
	// upstream is who served the reply that last cached the prefix behind a router
	upstream string
	// billed is what the last keep-alive was billed, when priced reports it was
	billed float64
	priced bool
	// ceiling, local and evicts are what the route tells the clock of a keep-alive's reply
	ceiling string
	local   bool
	evicts  time.Duration
}

// budget is one user message's idle keep-alives, shared by every run of its turn
type budget struct {
	turn        int64
	used        int
	spent, last float64
	ended       bool
}

// Status is what a chat's keep-alives are doing: inactive and why, or scheduled or refreshing with the next send, the keep-alives sent and
// the decision on the next one
type Status struct {
	State    string
	Reason   string
	Next     time.Time
	Warms    int
	Decision *Decision
}

// Arm arms keep-alives for the request that produced the response. A new user message, a turn other than the budget's, opens a budget and
// an idle stretch; a request of the same turn draws on the budget the turn already used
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
		// The edge still decides on this prompt at the moment its first keep-alive would have gone out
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

// ArmInFlight arms keep-alives for the request going out now, sending it again while its reply generates, so a reply that takes longer
// than the entry lives still finds its prompt cached. Each request the turn loop sends ends the keep-alives armed before it. The
// keep-alives are booked like a tool wait, bounded by the rewrite they prevent; the reply arms anew and the turn's end ends them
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

// FoldReply folds the turn loop's own reply into the clock, under the lock a keep-alive's fold takes: a keep-alive of the request awaiting
// this reply either moved its entry on before, and the reply counts from there, or folds after it. It returns the new event and where the
// sent request stopped extending the one answered before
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

// Unobserved records a reply of a runtime that builds its own requests on the route: the cache moved, and its window can not be known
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

// Restore takes the session's stored clock once per chat, or with none an assumed window from the fallback. A chat whose store could not
// be read is not restored, and its window stays unknown
func (c *Chat) Restore(clock *sessions.CacheClock, fallback Fallback) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clock.restore(clock, fallback, c.session)
	c.plan()
}

// Window returns the window of the session's next request, given the session's prompt and route now
func (c *Chat) Window(now time.Time, live Witness) *Window {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.clock.window(live)
}

// Snapshot returns the window of the session's next request and the send time of a keep-alive still awaiting its reply, zero when none
// is, read together so the fold of that reply never falls between the two
func (c *Chat) Snapshot() (*Window, time.Time) {
	live := c.host.owner.Witness(c.id())
	c.mu.Lock()
	defer c.mu.Unlock()
	c.see(live)
	return c.clock.window(live), c.inFlight
}

// Disabled reports keep-alives that missed on the session's live route, so the session sends no more
func (c *Chat) Disabled() bool {
	live := c.host.owner.Witness(c.id())
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.disabled(live)
}

// Status returns what the chat's keep-alives are doing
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

// EndTurn is the end of a turn: a session at a machine's pace stops its keep-alives, a person's chat keeps its budget and warms while
// idle. Edge moments offered while the turn ran are offered again
func (c *Chat) EndTurn() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.run == nil || !c.run.idle {
		c.stop("agent run settled", true)
	}
	c.tried, c.triedCold, c.triedMoved = nil, time.Time{}, false
	c.plan()
}

// Cancel ends the chat's keep-alives for the reason
func (c *Chat) Cancel(reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stop(reason, true)
}

// Tools tells the chat a batch of tool calls started or ended: keep-alives while one runs draw on the run's wait, not on the idle budget
func (c *Chat) Tools(running bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tools = running
}

// Reset starts the session afresh: its keep-alive miss, budget and edge latches no longer apply, an adaptive tier starts on 5m again, and
// a keep-alive from before stays out of the session's totals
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

// refusal returns why the request can never be kept warm, empty when it can, and records whether it carries cache markers
func (c *Chat) refusal(sent *provider.Sent) string {
	switch {
	case sent == nil || len(sent.Body) == 0:
		return "the wire keeps no copy of the request to send again"
	case c.pace.Skip:
		return "the parent agent keeps this prefix warm"
	case (*transport.Registry)(nil).CacheTime(c.settings(), nil, sent.Route) == "":
		return "prompt caching disabled"
	case markersOnly(sent.Mode) && !sent.Attempt.Marked:
		return "request carries no cache markers"
	case sent.Attempt.Budget:
		return "request cannot be replayed safely (budget thinking)"
	}
	c.marked = sent.Attempt.Marked
	return ""
}

// markersOnly reports an API whose prompt cache holds only what cache markers ask for
func markersOnly(mode provider.APIMode) bool {
	return mode == provider.ModeAnthropicMessages || mode == provider.ModeBedrockConverse
}

// arm makes the run the chat's keep-alive and schedules it
func (c *Chat) arm(r *run, live Witness, now time.Time) {
	c.run = r
	c.schedule(r, live, now)
	c.plan()
}

// clearRun takes the armed run away and cancels it, so a keep-alive it did not admit before is never sent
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

// stop ends the armed keep-alives for the reason, logged once per change of reason. A lifecycle stop, the turn loop's own next step,
// logs only when its run sent keep-alives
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

// stopAs stops for the reason only while nothing replaced the state a decision started from
func (c *Chat) stopAs(calls, resets int, reason string, lifecycle bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.dropped && c.calls == calls && c.resets == resets && c.run == nil {
		c.stop(reason, lifecycle)
	}
}

// schedule queues the run's next keep-alive at 5/6 of its entry's lifetime, with half the margin left before expiry as the latest it may
// still go. A run whose idle budget is over ends it at the moment the keep-alive would have gone, which the edge decides at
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

// endBudget ends the user message's budget and records the moment the edge decides at. A run that was replaced hands the end to its
// successor on the same budget, or with no run the edge decides on the prompt the clock holds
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

// carry records the ended budget on the prompt the clock holds now: the edge decides when its next keep-alive would have gone out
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

// refresh sends the run's keep-alive when it is due, on a goroutine of the host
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
			// The idle budget's money is spent: the edge decides now, as when its count is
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
			// Nothing went out, so the keep-alive spent nothing of what it reserved
			c.unreserve(r, reserved)
		}
		if c.run == r {
			c.stop("warm request failed: "+failed(err), false)
		}
		session, dropped := c.session, c.dropped
		c.mu.Unlock()
		log.Info().Err(err).Str("session", r.session).Msg("A prompt cache keep-alive failed")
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
	// The route store is a file: its rule is read before the chat's lock is taken again
	rule := host.routes.In(live.Profile).WarmingRule(r.sent.Route, r.marked, window.life, time.Now())
	c.mu.Lock()
	defer c.mu.Unlock()
	c.settle(r, response, miss, sentAt, live, rule)
}

// admit is the one send admission, in one step under the lock Cancel takes: the run checked still live, current and inside its deadline,
// and the keep-alive reserved, count and estimated cost. While a tool runs or the reply is awaited it draws on the run's wait, whose
// keep-alives together cost no more than the rewrite they prevent; otherwise on the user message's idle budget of Budget keep-alives. It
// returns the reserved cost, false when refused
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

// maySend reports whether the run may put a keep-alive on the wire now: still the armed run, not cancelled, still the live prompt, inside
// its deadline, its route not missed and keep-alives on. A refusal other than a cancel or a replacement stops the run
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

// ErrHeld is what an owner's Replay wraps for a keep-alive it held back before anything went out, such as one for a session whose turn was
// stopped or that another process runs: the keep-alive spent nothing, and its run stops
var ErrHeld = errors.New("The prompt cache keep-alive was held back before it went out.")

// admission is the key of what tells a keep-alive's replay whether its run still admits it
type admission struct{}

// Admitted reports whether the keep-alive the context sends may still renew its credential and go out again after its sign-in was refused,
// asked before the renewal and again before the resend: never once its run was cancelled, replaced, dropped, its prompt changed or its
// deadline passed, since a late refusal is the turn's to answer. True for a context that sends no keep-alive
func Admitted(ctx context.Context) bool {
	admitted, _ := ctx.Value(admission{}).(func() bool)
	return admitted == nil || admitted()
}

// admitted reports whether the run's keep-alive on the wire is still admitted, as admit judged it, stopping the run when not
func (c *Chat) admitted(r *run) bool {
	live := c.host.owner.Witness(c.id())
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.dropped && c.maySend(r, live, time.Now())
}

// failed names why a keep-alive's request failed in icebath's own words, never in the provider's: the reason the failure was read as, else
// its kind
func failed(err error) string {
	failure, refused := errors.AsType[*provider.APIError](err)
	switch {
	case errors.Is(err, transport.ErrUnbounded):
		return "the client cannot bound the replay's output cap"
	case errors.Is(err, ErrHeld):
		return "held back by the session's owner"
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

// record books the keep-alive's usage with the owner at the tier its request declared, folds it into the clock while the run still holds
// the live prompt, and reconciles the reservation with what it was billed, even for a run replaced meanwhile. It returns why keep-alives
// must stop when the reply did not prove a read at a known price, empty when it did
func (c *Chat) record(r *run, response *provider.Response, route provider.Route, decision Decision, sentAt time.Time, reserved float64,
	live Witness) string {
	c.mu.Lock()
	r.refreshing = false
	if response == nil || response.Usage == nil {
		c.inFlight = time.Time{}
		c.mu.Unlock()
		return "cache refresh returned no usage"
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
		Str("cost", cost).Float64("savings_usd", decision.Expected).Time("warm_until", until).Msg("A prompt cache keep-alive was sent")
	// A hit reads the prefix, and an automatic cache's hit also writes the few tokens past its last cached block: only a reply that wrote
	// more than it read, or read nothing, missed
	if usage.CacheRead <= 0 || usage.CacheWrite > usage.CacheRead {
		return fmt.Sprintf("%s (read=%d, write=%d, cost=%s)", missedPrefix, usage.CacheRead, usage.CacheWrite, cost)
	}
	if !known {
		return "cache refresh cost unavailable"
	}
	return ""
}

// foldKeepAlive folds a keep-alive's reply into the clock while its run still holds the live prompt, stamped with the prompt it was armed
// on. A run whose request's own reply folded already folds only as the latest send of the same prompt. A keep-alive of a request still
// awaiting its reply moves that request's entry on to its own send. It returns the event and what the fold teaches the route store, which
// the caller writes once the chat's lock is let go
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

// settle acts on a keep-alive's reply: a stop reason other than a miss stops the run, a miss that ends keep-alives for the session ends
// the budget now so the edge decides, and a hit or a survivable miss schedules the next keep-alive on the window the reply left, a miss
// counting the entry from its own send. rule is what the route store learned of the route, read before the chat's lock was taken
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
		// The miss wrote the whole prompt again at its send, so the entry lives from then for the lifetime just learned. An automatic cache
		// that reports no write left the clock where it was, so the send is the floor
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

// missEnds counts a keep-alive's miss and reports whether it ends keep-alives for the session. A reply of another upstream than the one
// that cached the prefix, or one that still read the stable prefix, is routing and not a cache that died: it is no real miss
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
	log.Info().Str("session", r.session).Str("kind", kind).Int("real_in_a_row", c.streak[0]).Msg("A prompt cache keep-alive missed")
	return c.streak[0] >= realMisses || c.streak[1] >= anyMisses
}

// uncharge takes a survivable miss's cost back off the money limit: the rewrite it paid for is what the keep-alives are bounded by, not
// one of them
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

// unreserve gives back a keep-alive's reservation that never went out
func (c *Chat) unreserve(r *run, reserved float64) {
	if r.inflightTool {
		r.toolWarms--
		r.toolSpent -= reserved
		return
	}
	r.budget.used--
	r.budget.spent -= reserved
}

// disable ends keep-alives for the session on the route the run was armed on, remembered for a chat made again for the session. A miss of
// a session reset since warms the new one afresh
func (c *Chat) disable(r *run) {
	if r.resets != c.resets {
		return
	}
	route := r.witness.Route
	c.missed = &route
	c.host.missed.put(r.session, route)
	log.Info().Str("session", r.session).Msg("Prompt cache keep-alives are off for the session, since they missed")
}

// disabled reports keep-alives that missed on the live route
func (c *Chat) disabled(live Witness) bool {
	return c.missed != nil && *c.missed == live.Route
}

// current reports a run armed on the request the turn loop sent last, before no reset, on the live route
func (c *Chat) current(r *run, live Witness) bool {
	return r.calls == c.calls && r.resets == c.resets && r.witness.Route == live.Route
}

// stale returns why the run no longer sends the live prompt again, empty while it does
func (c *Chat) stale(r *run, live Witness) string {
	if !c.current(r, live) || live != r.witness {
		return "conversation context changed"
	}
	return ""
}

// booked reports a keep-alive that spends the run's wait now, a tool running or the reply generating, and not the idle budget
func (c *Chat) booked(r *run) bool {
	return r.awaiting || c.tools
}

// quote returns what the keep-alives the next one draws on spent, and what the last one was billed
func (c *Chat) quote(r *run) (float64, float64) {
	if c.booked(r) {
		return r.toolSpent, r.budget.last
	}
	return r.budget.spent, r.budget.last
}

// guaranteed returns the entry the clock guarantees warm now, with a known tier
func (c *Chat) guaranteed(live Witness, now time.Time) (span, bool) {
	w := c.clock.window(live)
	if !Warm(w, now) {
		return span{}, false
	}
	life, ok := Tiers[w.Tier]
	if !ok {
		return span{}, false
	}
	return span{until: w.Guaranteed, life: life, tier: w.Tier}, true
}

// ceilingOf returns the longest tier the route keeps: the one the clock's newest reply on the route was folded with, else the one the
// route's provider settings and kind declare
func (c *Chat) ceilingOf(route provider.Route) string {
	if e := c.clock.event; e != nil && e.Destination == RouteOf(route) {
		return e.Ceiling
	}
	return (*transport.Registry)(nil).Ceiling(c.settings(), route)
}

// settings returns the session's settings the owner gave, else the host's. Callers hold the chat's lock
func (c *Chat) settings() *config.Config {
	if c.cfg != nil {
		return c.cfg
	}
	return c.host.cfg
}

// Use gives the chat the settings of its session, which its keep-alives, their prices and its cache times are read under
func (c *Chat) Use(settings *config.Config) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cfg = settings
}

// sameAttempt reports two records of one attempt
func sameAttempt(a, b *provider.Sent) bool {
	return a != nil && b != nil && a.At.Equal(b.At) && a.URL == b.URL && bytes.Equal(a.Body, b.Body)
}

// keepWarm reports keep-alives on in the settings
func keepWarm(cfg *config.Config) bool {
	return cfg == nil || cfg.GetBool(promptcacheconfig.KeepWarm)
}

// cap returns the smallest output cap a keep-alive on the route carries: 1, or the least the model is known to take
func (h *Host) cap(cfg *config.Config, route provider.Route) int {
	return max(1, transport.Know(h.ctx, h.knower, cfg, route, "").Facts.MinOutput)
}

// image returns the tokens one image costs on the route under the settings given, as transport.ImagePrice gives it
func (h *Host) image(cfg *config.Config, route provider.Route) int {
	return transport.ImagePrice(h.knower, cfg, route)
}

// evicts returns how long after its last request the route's server unloads the model, zero for no unload on a timer
func (h *Host) evicts(cfg *config.Config, route provider.Route) time.Duration {
	if spec := h.models.Spec(route); spec.Evicts != nil {
		return spec.Evicts(cfg, route)
	}
	return 0
}

// learned returns the entry as the route store learned the route really keeps it: false with the rule when keep-alives can not pay on
// it, the entry shortened to a learned lifetime, never past its tier, or the entry as it is
func (h *Host) learned(route provider.Route, marked bool, window span, now time.Time) (span, string, bool) {
	return learnedBy(h.routes, route, marked, window, now)
}

// learnedBy is learned against the store given, the store of the session's profile for a chat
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

// decide prices one keep-alive of the prompt on the route against the rewrite at tier it prevents. It refuses when the estimator that
// bills a keep-alive can not price its read or the write it prevents: a missing cache price never reads as free
func (h *Host) decide(cfg *config.Config, route provider.Route, tier string, marked bool, cached, uncached int64, paid, observed float64,
	output int) Decision {
	price, ok := h.models.ShownPrice(cfg, route)
	if !ok {
		price = provider.Price{}
	}
	if Tiers[tier] >= time.Hour {
		price = longWrites(price)
	}
	decision := Evaluate(price, cached, uncached, paid, observed, int64(output))
	if decision.Action == warmAction && !h.priced(cfg, route, tier, marked, cached, uncached, output) {
		decision.Available, decision.Action = false, stopAction
	}
	return decision
}

// priced reports whether the route's estimator prices both a keep-alive and the miss it prevents: a write of the prefix behind cache
// markers at the tier it would be written for, or the whole prompt again as input on an automatic cache
func (h *Host) priced(cfg *config.Config, route provider.Route, tier string, marked bool, cached, uncached int64, output int) bool {
	refresh := provider.Usage{Input: uncached, Output: int64(output), CacheRead: cached}
	miss := provider.Usage{Input: uncached, Output: int64(output), CacheWrite: cached}.WithWriteTier(tier)
	if !marked {
		miss = provider.Usage{Input: uncached + cached, Output: int64(output)}
	}
	return h.models.Cost(h.ctx, cfg, route, refresh).USD != nil && h.models.Cost(h.ctx, cfg, route, miss).USD != nil
}

// longWrites prices cache writes at the rate of writes kept an hour or longer: the stated one, else twice the input rate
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
