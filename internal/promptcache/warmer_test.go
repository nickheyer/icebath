package promptcache

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	promptcacheconfig "github.com/lotekrelay/icebath/v2/internal/promptcache/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
)

// acmeKind is a synthetic provider spec for warmer pricing tests.
type acmeKind struct{}

func (acmeKind) Specs() []provider.Spec {
	return []provider.Spec{{Name: "acme-kind", BaseURL: "https://api.acme.test/v1", Mode: provider.ModeChatCompletions, Auth: provider.AuthAPIKey}}
}

// acmeListing provides synthetic model pricing for warmer tests (USD per million tokens).
type acmeListing struct{}

func (acmeListing) Kinds() []string { return []string{"acme-kind"} }

func (acmeListing) List(_ context.Context, env *models.Env) ([]provider.Facts, bool) {
	if env.Route.Spec != "acme-kind" {
		return nil, false
	}
	return []provider.Facts{
		{ID: "acme/fast-1", Kind: "chat", Window: 400_000, Price: &provider.Price{Input: "5", Output: "25", CacheRead: "0.5", CacheWrite: "6.25"}},
		{ID: "acme/plain-1", Kind: "chat", Window: 400_000, Price: &provider.Price{Input: "5", Output: "25"}},
	}, true
}

// acmeRoute returns a synthetic route for model.
func acmeRoute(model string) provider.Route {
	return provider.Route{Provider: "own", Spec: "acme-kind", Model: model, BaseURL: "https://api.acme.test/v1"}
}

// answer scripts one fakeOwner.Replay outcome with optional synchronization channels.
type answer struct {
	response *provider.Response
	err      error
	started  chan struct{}
	gate     chan struct{}
}

// fakeOwner is a test Owner stub that serves scripted Replay answers and records accounting callbacks.
type fakeOwner struct {
	mu         sync.Mutex
	models     *models.Models
	cfg        *config.Config
	route      provider.Route
	generation int64
	rewrites   int
	answers    []answer
	replays    []replayed
	accounted  []provider.Usage
	tiers      []string
	changed    []string
	acted      chan string
}

type replayed struct {
	session string
	body    string
	cap     int
	at      time.Time
}

func (o *fakeOwner) Replay(ctx context.Context, session string, sent *provider.Sent, cap int) (*provider.Response, provider.Route, error) {
	o.mu.Lock()
	o.replays = append(o.replays, replayed{session: session, body: string(sent.Body), cap: cap, at: time.Now()})
	if len(o.answers) == 0 {
		o.mu.Unlock()
		return nil, provider.Route{}, errors.New("no scripted replay answer queued")
	}
	a := o.answers[0]
	o.answers = o.answers[1:]
	route := o.route
	o.mu.Unlock()
	if a.started != nil {
		close(a.started)
	}
	if a.gate != nil {
		<-a.gate
	}
	return a.response, route, a.err
}

func (o *fakeOwner) Account(_ string, route provider.Route, usage provider.Usage, tier string, _ *Event) (float64, bool) {
	cost := o.models.Cost(context.Background(), o.cfg, route, usage.WithWriteTier(tier))
	o.mu.Lock()
	defer o.mu.Unlock()
	o.accounted = append(o.accounted, usage)
	o.tiers = append(o.tiers, tier)
	return cost.Amount(), cost.USD != nil
}

func (o *fakeOwner) Witness(session string) Witness {
	o.mu.Lock()
	defer o.mu.Unlock()
	return Witness{Session: session, Generation: o.generation, Rewrites: o.rewrites, Route: RouteOf(o.route)}
}

func (o *fakeOwner) Act(session, action string) {
	if o.acted != nil {
		o.acted <- session + " " + action
	}
}

func (o *fakeOwner) Changed(session string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.changed = append(o.changed, session)
}

// answer appends scripted replay responses.
func (o *fakeOwner) answer(answers ...answer) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.answers = append(o.answers, answers...)
}

// sent returns the number of recorded Replay calls.
func (o *fakeOwner) sent() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.replays)
}

// warming creates a Host and fakeOwner backed by a temporary profile and acme pricing.
func warming(t *testing.T) (*Host, *fakeOwner) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	p := provider.New(cfg)
	p.Register(acmeKind{})
	m := models.New(cfg, &p.Registry)
	transportconfig.Register(cfg)
	promptcacheconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cfg.ProfileDir("default"), "cache"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Set(modelsconfig.DevEnabled, false); err != nil {
		t.Fatal(err)
	}
	m.Register(acmeListing{})
	route := acmeRoute("acme/fast-1")
	// Warm model listing cache so ShownPrice matches billed rates.
	for _, model := range []string{"acme/fast-1", "acme/plain-1"} {
		if cost := m.Cost(context.Background(), cfg, acmeRoute(model), provider.Usage{Input: 1}); cost.USD == nil {
			t.Fatalf("expected non-nil cost for %s, got %+v", model, cost)
		}
	}
	o := &fakeOwner{models: m, cfg: cfg, route: route}
	h := New(context.Background(), cfg, nil, m, o)
	t.Cleanup(h.Close)
	return h, o
}

// turnBody is a sample request payload with a multi-thousand-token system prompt.
var turnBody = `{"model":"acme/fast-1","system":"` + strings.Repeat("be brief and exact in every answer you give. ", 250) +
	`","messages":[{"role":"user","content":"hi"}]}`

// turnSent creates a marked 5m request sent at at.
func turnSent(route provider.Route, at time.Time) *provider.Sent {
	return &provider.Sent{Route: route, Mode: provider.ModeChatCompletions, Body: []byte(turnBody), At: at,
		Attempt: provider.Attempt{Marked: true, Marker: "5m"}}
}

// Synthetic token counts for the cached prefix and uncached tail.
const (
	prefix = 100_000
	tail   = 50
)

// armed folds a 5m cache write reply and arms keep-alives for turn 1.
func armed(t *testing.T, c *Chat, route provider.Route, at time.Time, pace Pace) *provider.Sent {
	t.Helper()
	sent := turnSent(route, at)
	usage := provider.Usage{Input: tail, CacheWrite: prefix, Output: 10}
	c.FoldReply(Fold{Usage: usage, Route: route, Sent: sent})
	c.Arm(sent, &provider.Response{Usage: &usage}, 1, pace)
	return sent
}

// held detaches and returns the chat's active keep-alive run from the scheduler queue.
func held(c *Chat) *run {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.run
	if r != nil {
		c.host.drop(r.ticket)
		r.ticket = nil
	}
	return r
}

// fire immediately invokes the chat's armed keep-alive refresh.
func fire(c *Chat) bool {
	r := held(c)
	if r == nil {
		return false
	}
	c.refresh(c.host.ctx, r)
	return true
}

// hit returns a keep-alive answer that read the entire prefix.
func hit() answer {
	return answer{response: &provider.Response{Usage: &provider.Usage{Input: tail, CacheRead: prefix, Output: 1}}}
}

// missed returns a keep-alive answer that read partial tokens and rewrote the remainder.
func missed(read int64, upstream string) answer {
	return answer{response: &provider.Response{Upstream: upstream, Usage: &provider.Usage{Input: tail, CacheRead: read, CacheWrite: prefix - read,
		Output: 1}}}
}

func inactive(t *testing.T, c *Chat, reason string) {
	t.Helper()
	if s := c.Status(); s.State != "inactive" || !strings.Contains(s.Reason, reason) {
		t.Fatalf("status = (%s, %q), want (inactive, contains %q)", s.State, s.Reason, reason)
	}
}

// Verify keep-alive fires at 5/6 of TTL with minimal output cap, records usage, and extends the cache window.
func TestAKeepAliveFiresAtItsDueTimeThroughTheOwner(t *testing.T) {
	h, o := warming(t)
	c := h.Chat("s1")
	started := make(chan struct{})
	a := hit()
	a.started = started
	o.answer(a)
	// Backdate write by ~250s so the first keep-alive fires within milliseconds.
	written := time.Now().Add(-250*time.Second + 20*time.Millisecond)
	due := written.Add(250 * time.Second)
	armed(t, c, o.route, written, Pace{})
	if s := c.Status(); s.State == "inactive" {
		t.Fatalf("expected keep-alive to be armed, got %+v", s)
	}
	arrives(t, "keep-alive replay", started)
	// Wait until Owner.Changed fires and the next keep-alive is scheduled past due.
	eventually(t, "keep-alive settlement", func() bool {
		o.mu.Lock()
		notified := len(o.changed)
		o.mu.Unlock()
		s := c.Status()
		return notified == 1 && s.State == "scheduled" && s.Next.After(due)
	})
	warms := c.Status().Warms
	w := c.Window(time.Now(), Witness{Session: "s1", Route: RouteOf(o.route)})
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.replays) != 1 || o.replays[0].cap != 1 || o.replays[0].body != turnBody || o.replays[0].session != "s1" {
		t.Fatalf("unexpected replays: %+v", o.replays)
	}
	if o.replays[0].at.Before(due) {
		t.Fatalf("keep-alive sent %s before due time", due.Sub(o.replays[0].at))
	}
	if len(o.accounted) != 1 || o.accounted[0].CacheRead != prefix || o.tiers[0] != "" || warms != 1 {
		t.Fatalf("unexpected accounting: accounted=%+v tiers=%v warms=%d", o.accounted, o.tiers, warms)
	}
	if w == nil || !w.Guaranteed.After(written.Add(5*time.Minute)) || w.Guaranteed.After(o.replays[0].at.Add(5*time.Minute)) {
		t.Fatalf("keep-alive did not advance cache window: %+v", w)
	}
}

// Verify Arm refuses ineligible requests with the expected stop reasons.
func TestArmRefusesWhatCanNeverBeKeptWarm(t *testing.T) {
	now := time.Now()
	usage := provider.Usage{Input: tail, CacheWrite: prefix, Output: 10}
	for _, c := range []struct {
		name   string
		change func(h *Host, sent *provider.Sent, pace *Pace, response **provider.Response)
		reason string
	}{
		{"no request body", func(_ *Host, sent *provider.Sent, _ *Pace, _ **provider.Response) { sent.Body = nil },
			"request body unavailable for replay"},
		{"parent-warmed session", func(_ *Host, _ *provider.Sent, pace *Pace, _ **provider.Response) { pace.Skip = true },
			"parent agent manages prefix warming"},
		{"prompt caching off", func(h *Host, _ *provider.Sent, _ *Pace, _ **provider.Response) {
			if err := h.cfg.Set(transportconfig.PromptCacheTTL, transportconfig.CacheOff); err != nil {
				panic(err)
			}
		}, "prompt caching disabled"},
		{"unmarked markers-only mode", func(_ *Host, sent *provider.Sent, _ *Pace, _ **provider.Response) {
			sent.Mode, sent.Attempt.Marked = provider.ModeAnthropicMessages, false
		}, "request has no cache markers"},
		{"budget thinking", func(_ *Host, sent *provider.Sent, _ *Pace, _ **provider.Response) { sent.Attempt.Budget = true },
			"request cannot be replayed safely (budget thinking)"},
		{"keep-alives off", func(h *Host, _ *provider.Sent, _ *Pace, _ **provider.Response) {
			if err := h.cfg.Set(promptcacheconfig.KeepWarm, false); err != nil {
				panic(err)
			}
		}, keepWarmOff},
		{"no prompt size", func(_ *Host, _ *provider.Sent, _ *Pace, response **provider.Response) {
			*response = &provider.Response{}
		},
			"prompt size unavailable"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, o := warming(t)
			chat := h.Chat("s1")
			sent := turnSent(o.route, now)
			chat.FoldReply(Fold{Usage: usage, Route: o.route, Sent: sent})
			pace, response := Pace{}, &provider.Response{Usage: &usage}
			c.change(h, sent, &pace, &response)
			chat.Arm(sent, response, 1, pace)
			inactive(t, chat, c.reason)
			if fire(chat) || o.sent() != 0 {
				t.Fatalf("expected no keep-alive to be armed or sent, got %d", o.sent())
			}
		})
	}
	// Verify unguaranteed windows, sub-minimum prefixes, and routes lacking cache pricing do not warm.
	h, o := warming(t)
	c := h.Chat("s1")
	c.Arm(turnSent(o.route, now), &provider.Response{Usage: &usage}, 1, Pace{})
	inactive(t, c, "cache window not guaranteed warm")
	small := provider.Usage{Input: tail, CacheWrite: 900}
	c.FoldReply(Fold{Usage: small, Route: o.route, Sent: turnSent(o.route, now)})
	c.Arm(turnSent(o.route, now), &provider.Response{Usage: &small}, 1, Pace{})
	inactive(t, c, "cache economics unavailable")
	plain := acmeRoute("acme/plain-1")
	o.mu.Lock()
	o.route = plain
	o.mu.Unlock()
	p := h.Chat("s2")
	p.FoldReply(Fold{Usage: usage, Route: plain, Sent: turnSent(plain, now)})
	p.Arm(turnSent(plain, now), &provider.Response{Usage: &usage}, 1, Pace{})
	inactive(t, p, "cache economics unavailable")
	if o.sent() != 0 {
		t.Fatalf("expected 0 keep-alives sent, got %d", o.sent())
	}
}

// Verify idle warming is capped at Budget per user turn, sets the edge check time, and resets on the next turn.
func TestAnIdleStretchGetsThreeKeepAlives(t *testing.T) {
	h, o := warming(t)
	c := h.Chat("s1")
	armed(t, c, o.route, time.Now(), Pace{})
	o.answer(hit(), hit(), hit(), hit())
	for i := 1; i <= Budget; i++ {
		if !fire(c) || o.sent() != i {
			t.Fatalf("keep-alive %d failed: sent=%d", i, o.sent())
		}
	}
	fire(c)
	if o.sent() != Budget {
		t.Fatalf("sent=%d keep-alives, want budget limit %d", o.sent(), Budget)
	}
	inactive(t, c, "warm budget spent")
	c.mu.Lock()
	ended := c.spent
	c.mu.Unlock()
	if ended == nil {
		t.Fatal("expected spent budget edge timestamp")
	}
	size := Size{Enabled: true, Threshold: 100_000, Context: 80_000}
	if edge := c.Decision(false, ended.due, size, Pace{}); edge.Compact != due || edge.Action != Compact {
		t.Fatalf("edge at budget end = %+v, want Compact", edge)
	}
	// Same turn reuses the exhausted budget; turn 2 opens a fresh budget.
	armed(t, c, o.route, time.Now(), Pace{})
	inactive(t, c, "warm budget spent this turn")
	sent := turnSent(o.route, time.Now())
	usage := provider.Usage{Input: tail, CacheWrite: prefix}
	c.FoldReply(Fold{Usage: usage, Route: o.route, Sent: sent})
	c.Arm(sent, &provider.Response{Usage: &usage}, 2, Pace{})
	if s := c.Status(); s.State != "scheduled" {
		t.Fatalf("turn 2 status = %+v, want scheduled", s)
	}
}

// Verify tool-wait keep-alives draw from wait cost (bounded by prevented write cost) rather than the idle budget.
func TestAToolWaitIsKeptWarmUpToOneRewrite(t *testing.T) {
	h, o := warming(t)
	c := h.Chat("s1")
	armed(t, c, o.route, time.Now(), Pace{})
	c.Tools(true)
	for range 20 {
		o.answer(hit())
	}
	for range 20 {
		if !fire(c) {
			break
		}
	}
	d := Evaluate(provider.Price{Input: "5", Output: "25", CacheRead: "0.5", CacheWrite: "6.25"}, prefix, tail, 0, 0, 1)
	sent := float64(o.sent())
	if sent == 0 || sent*d.Warm > d.Miss || d.Miss >= (sent+1)*d.Warm {
		t.Fatalf("unexpected tool-wait keep-alive count %v at %v vs miss %v", sent, d.Warm, d.Miss)
	}
	inactive(t, c, "refreshes would cost more than the cache write they prevent")
	c.mu.Lock()
	used := c.budget.used
	c.mu.Unlock()
	if used != 0 {
		t.Fatalf("tool wait consumed %d idle budget, want 0", used)
	}
}

// Verify two consecutive real misses disable keep-alives for the session/route across Drop, while one stray miss retries without spend.
func TestTwoRealMissesInARowEndKeepAlivesForTheSession(t *testing.T) {
	h, o := warming(t)
	c := h.Chat("s1")
	armed(t, c, o.route, time.Now(), Pace{})
	o.answer(missed(0, ""), missed(0, ""))
	fire(c)
	c.mu.Lock()
	streak, spent, used := c.streak, c.budget.spent, c.budget.used
	c.mu.Unlock()
	if streak != [2]int{1, 1} || spent != 0 || used != 1 {
		t.Fatalf("after one miss: streak=%v spent=%v used=%d, want [1 1]/0/1", streak, spent, used)
	}
	if s := c.Status(); s.State != "scheduled" {
		t.Fatalf("single stray miss stopped keep-alives: %+v", s)
	}
	fire(c)
	inactive(t, c, missedPrefix)
	if !c.Disabled() {
		t.Fatal("expected two consecutive real misses to disable keep-alives")
	}
	armed(t, c, o.route, time.Now(), Pace{})
	inactive(t, c, warmingDisabled)
	h.Drop("s1")
	again := h.Chat("s1")
	if !again.Disabled() {
		t.Fatal("expected recreated chat to retain disabled miss state")
	}
	// Route changes and Reset clear the disabled state.
	other := acmeRoute("acme/fast-1")
	other.BaseURL = "https://eu.api.acme.test/v1"
	o.mu.Lock()
	o.route = other
	o.mu.Unlock()
	if again.Disabled() {
		t.Fatal("miss on one route should not disable another route")
	}
	o.mu.Lock()
	o.route = acmeRoute("acme/fast-1")
	o.mu.Unlock()
	again.Reset()
	if again.Disabled() {
		t.Fatal("expected Reset to clear disabled miss state")
	}
	if o.sent() != 2 {
		t.Fatalf("sent=%d, want 2", o.sent())
	}
}

// Verify partial reads and upstream switches do not count as real misses, hits clear streaks, and 3 total misses disable.
func TestPartialReadsAndUpstreamSwitchesAreNoRealMisses(t *testing.T) {
	h, o := warming(t)
	c := h.Chat("s1")
	armed(t, c, o.route, time.Now(), Pace{})
	// A reply writing <= read tokens is a hit; partial reads and upstream switches keep real-miss streak at 0.
	o.answer(missed(prefix/5, "up-1"), missed(0, "up-2"), missed(prefix/2, ""), missed(prefix/5, ""), missed(prefix/5, ""))
	fire(c)
	fire(c)
	c.mu.Lock()
	streak := c.streak
	c.mu.Unlock()
	if streak != [2]int{0, 2} || c.Disabled() {
		t.Fatalf("streak = %v, want [0 2] and not disabled", streak)
	}
	fire(c)
	c.mu.Lock()
	streak = c.streak
	c.mu.Unlock()
	if streak != [2]int{} {
		t.Fatalf("hit did not reset streak: %v", streak)
	}
	// Turn 2 opens a fresh budget; three partial reads in a row disable keep-alives.
	sent := turnSent(o.route, time.Now())
	usage := provider.Usage{Input: tail, CacheWrite: prefix}
	c.FoldReply(Fold{Usage: usage, Route: o.route, Sent: sent})
	c.Arm(sent, &provider.Response{Usage: &usage}, 2, Pace{})
	o.answer(missed(prefix/5, ""))
	fire(c)
	fire(c)
	if c.Disabled() {
		t.Fatal("two partial reads should not disable keep-alives")
	}
	fire(c)
	if !c.Disabled() {
		t.Fatal("three consecutive misses should disable keep-alives")
	}
}

// Verify ErrUnbounded refunds the reservation while sent failures retain the usage count.
func TestAnUnsentKeepAliveGivesItsReservationBack(t *testing.T) {
	h, o := warming(t)
	c := h.Chat("s1")
	armed(t, c, o.route, time.Now(), Pace{})
	o.answer(answer{err: transport.ErrUnbounded})
	fire(c)
	c.mu.Lock()
	used, spent := c.budget.used, c.budget.spent
	c.mu.Unlock()
	if used != 0 || spent != 0 {
		t.Fatalf("unsent keep-alive left used=%d spent=%v, want 0/0", used, spent)
	}
	inactive(t, c, "warm request failed: ")
	// Other errors occurred on the wire and remain counted.
	armed(t, c, o.route, time.Now(), Pace{})
	o.answer(answer{err: errors.New("provider stalled")})
	fire(c)
	c.mu.Lock()
	used = c.budget.used
	c.mu.Unlock()
	if used != 1 {
		t.Fatalf("sent failure left used=%d, want 1", used)
	}
}

// Verify dropping a chat with an in-flight keep-alive accounts the reply without updating the clock or scheduling more runs.
func TestAChatDroppedWhileItsKeepAliveIsInFlight(t *testing.T) {
	h, o := warming(t)
	c := h.Chat("s1")
	armed(t, c, o.route, time.Now(), Pace{})
	before := c.Window(time.Now(), o.Witness("s1"))
	started, gate := make(chan struct{}), make(chan struct{})
	a := hit()
	a.started, a.gate = started, gate
	o.answer(a, hit())
	done := make(chan struct{})
	go func() {
		defer close(done)
		fire(c)
	}()
	<-started
	h.Drop("s1")
	close(gate)
	<-done
	o.mu.Lock()
	accounted, changed := len(o.accounted), len(o.changed)
	o.mu.Unlock()
	if accounted != 1 || changed != 0 {
		t.Fatalf("dropped chat: accounted=%d changed=%d, want 1/0", accounted, changed)
	}
	if after := c.Window(time.Now(), o.Witness("s1")); !after.Guaranteed.Equal(before.Guaranteed) {
		t.Fatalf("dropped chat clock moved from %v to %v", before.Guaranteed, after.Guaranteed)
	}
	if fire(c) || o.sent() != 1 {
		t.Fatalf("dropped chat sent %d keep-alives, want 1", o.sent())
	}
	h.timers.Lock()
	queued := len(h.queue)
	h.timers.Unlock()
	if queued != 0 {
		t.Fatalf("dropped chat left %d queued actions", queued)
	}
}

// Verify Cancel and finite EndTurn stop warming, while interactive EndTurn keeps idle warming active.
func TestNothingGoesOutAfterCancelOrTheEndOfAMachinesTurn(t *testing.T) {
	h, o := warming(t)
	c := h.Chat("s1")
	o.answer(hit(), hit(), hit())
	armed(t, c, o.route, time.Now(), Pace{})
	r := held(c)
	c.Cancel("user stopped")
	c.refresh(h.ctx, r)
	inactive(t, c, "user stopped")

	armed(t, c, o.route, time.Now(), Pace{Finite: true})
	r = held(c)
	c.EndTurn()
	c.refresh(h.ctx, r)
	inactive(t, c, "agent run settled")
	if o.sent() != 0 {
		t.Fatalf("expected 0 keep-alives after Cancel/EndTurn, got %d", o.sent())
	}

	sent := turnSent(o.route, time.Now())
	usage := provider.Usage{Input: tail, CacheWrite: prefix}
	c.FoldReply(Fold{Usage: usage, Route: o.route, Sent: sent})
	c.Arm(sent, &provider.Response{Usage: &usage}, 2, Pace{})
	c.EndTurn()
	if !fire(c) || o.sent() != 1 {
		t.Fatalf("interactive EndTurn should continue idle warming: sent=%d, want 1", o.sent())
	}
	// New turn requests replace prior runs, and context changes abort pending refreshes.
	r = held(c)
	c.ArmInFlight(turnSent(o.route, time.Now()), 3)
	c.refresh(h.ctx, r)
	o.mu.Lock()
	o.generation++
	o.mu.Unlock()
	fire(c)
	if o.sent() != 1 {
		t.Fatalf("sent=%d for replaced/stale run, want 1", o.sent())
	}
}

// Verify ArmInFlight schedules wait-funded warming for marked requests and skips unproven automatic routes.
func TestArmInFlightKeepsTheRequestOnTheWireWarm(t *testing.T) {
	h, o := warming(t)
	c := h.Chat("s1")
	sent := turnSent(o.route, time.Now())
	c.ArmInFlight(sent, 1)
	s := c.Status()
	if s.State != "scheduled" || s.Next.Sub(sent.At) != 250*time.Second {
		t.Fatalf("in-flight marked status = %+v, want scheduled at +250s", s)
	}
	automatic := turnSent(o.route, time.Now())
	automatic.Attempt = provider.Attempt{}
	fresh := h.Chat("s2")
	fresh.ArmInFlight(automatic, 1)
	inactive(t, fresh, "no cache window to keep warm (no markers, nothing proven)")
	// In-flight keep-alives charge toolWarms, not idle budget.used.
	o.answer(hit())
	fire(c)
	c.mu.Lock()
	toolWarms, used := 0, 0
	if c.run != nil {
		toolWarms, used = c.run.toolWarms, c.run.budget.used
	}
	c.mu.Unlock()
	if toolWarms != 1 || used != 0 {
		t.Fatalf("in-flight warm counted toolWarms=%d used=%d, want 1/0", toolWarms, used)
	}
}
