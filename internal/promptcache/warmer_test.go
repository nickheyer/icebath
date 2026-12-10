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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	promptcacheconfig "github.com/nickheyer/icebath/v2/internal/promptcache/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
)

// The made-up kind the warmer tests price, as a provider plugin describes it
type acmeKind struct{}

func (acmeKind) Specs() []provider.Spec {
	return []provider.Spec{{Name: "acme-kind", BaseURL: "https://api.acme.test/v1", Mode: provider.ModeChatCompletions, Auth: provider.AuthAPIKey}}
}

// The kind's listing: a model with every cache rate, upstream's test rates in USD per million tokens, and one that states no cache rate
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

// A route of the made-up kind to the model
func acmeRoute(model string) provider.Route {
	return provider.Route{Provider: "own", Spec: "acme-kind", Model: model, BaseURL: "https://api.acme.test/v1"}
}

// One keep-alive's answer: the reply, a failure, and a gate the replay waits on after it says it started
type answer struct {
	response *provider.Response
	err      error
	started  chan struct{}
	gate     chan struct{}
}

// An owner that answers keep-alives from a queue, books them at the catalog's price, and keeps what the host told it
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
		return nil, provider.Route{}, errors.New("The test queued no answer.")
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

// Queues the answers of the next keep-alives
func (o *fakeOwner) answer(answers ...answer) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.answers = append(o.answers, answers...)
}

// How many keep-alives went out
func (o *fakeOwner) sent() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.replays)
}

// A host over a fresh profile whose catalog prices the made-up kind, with keep-alives on and the cache duration automatic, and its owner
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
	// The listing is read once, as a turn's own request reads it, so the price shown is the one billed
	for _, model := range []string{"acme/fast-1", "acme/plain-1"} {
		if cost := m.Cost(context.Background(), cfg, acmeRoute(model), provider.Usage{Input: 1}); cost.USD == nil {
			t.Fatalf("the catalog prices nothing of %s: %+v", model, cost)
		}
	}
	o := &fakeOwner{models: m, cfg: cfg, route: route}
	h := New(context.Background(), cfg, nil, m, o)
	t.Cleanup(h.Close)
	return h, o
}

// The body of the turn's request: a system prompt of a few thousand tokens every request shares, and one message
var turnBody = `{"model":"acme/fast-1","system":"` + strings.Repeat("be brief and exact in every answer you give. ", 250) +
	`","messages":[{"role":"user","content":"hi"}]}`

// A request of the turn with cache markers asking for 5m, sent at the moment
func turnSent(route provider.Route, at time.Time) *provider.Sent {
	return &provider.Sent{Route: route, Mode: provider.ModeChatCompletions, Body: []byte(turnBody), At: at,
		Attempt: provider.Attempt{Marked: true, Marker: "5m"}}
}

// The cached prefix and the tail of the turn's prompt
const (
	prefix = 100_000
	tail   = 50
)

// Folds the turn's reply, which wrote the prefix at 5m when it was sent, and arms keep-alives for it in turn 1 at the pace
func armed(t *testing.T, c *Chat, route provider.Route, at time.Time, pace Pace) *provider.Sent {
	t.Helper()
	sent := turnSent(route, at)
	usage := provider.Usage{Input: tail, CacheWrite: prefix, Output: 10}
	c.FoldReply(Fold{Usage: usage, Route: route, Sent: sent})
	c.Arm(sent, &provider.Response{Usage: &usage}, 1, pace)
	return sent
}

// The keep-alive the chat holds, taken out of the scheduler's queue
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

// Fires the chat's armed keep-alive now, as the scheduler does at its due time, and reports whether one was armed
func fire(c *Chat) bool {
	r := held(c)
	if r == nil {
		return false
	}
	c.refresh(c.host.ctx, r)
	return true
}

// A keep-alive reply that read the whole prefix back
func hit() answer {
	return answer{response: &provider.Response{Usage: &provider.Usage{Input: tail, CacheRead: prefix, Output: 1}}}
}

// A keep-alive reply that read back what it read and wrote the rest again, from the upstream
func missed(read int64, upstream string) answer {
	return answer{response: &provider.Response{Upstream: upstream, Usage: &provider.Usage{Input: tail, CacheRead: read, CacheWrite: prefix - read,
		Output: 1}}}
}

func inactive(t *testing.T, c *Chat, reason string) {
	t.Helper()
	if s := c.Status(); s.State != "inactive" || !strings.Contains(s.Reason, reason) {
		t.Fatalf("the keep-alives are %s for %q, want inactive for %q", s.State, s.Reason, reason)
	}
}

// A keep-alive fires through the owner at 5/6 of the entry's life with the smallest output cap and the request as it was sent, is booked
// at the tier the request declared, and moves the entry on from its own send
func TestAKeepAliveFiresAtItsDueTimeThroughTheOwner(t *testing.T) {
	h, o := warming(t)
	c := h.Chat("s1")
	started := make(chan struct{})
	a := hit()
	a.started = started
	o.answer(a)
	// Written 250s less a few milliseconds ago, so the keep-alive is due in those milliseconds
	written := time.Now().Add(-250*time.Second + 20*time.Millisecond)
	due := written.Add(250 * time.Second)
	armed(t, c, o.route, written, Pace{})
	if s := c.Status(); s.State == "inactive" {
		t.Fatalf("the keep-alive was not armed: %+v", s)
	}
	arrives(t, "the keep-alive", started)
	// Settled once the owner heard of it and the next keep-alive is scheduled past the first one's moment
	eventually(t, "the keep-alive's settling", func() bool {
		o.mu.Lock()
		told := len(o.changed)
		o.mu.Unlock()
		s := c.Status()
		return told == 1 && s.State == "scheduled" && s.Next.After(due)
	})
	warms := c.Status().Warms
	w := c.Window(time.Now(), Witness{Session: "s1", Route: RouteOf(o.route)})
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.replays) != 1 || o.replays[0].cap != 1 || o.replays[0].body != turnBody || o.replays[0].session != "s1" {
		t.Fatalf("the keep-alives sent were %+v", o.replays)
	}
	if o.replays[0].at.Before(due) {
		t.Fatalf("the keep-alive went out %s before its moment", due.Sub(o.replays[0].at))
	}
	if len(o.accounted) != 1 || o.accounted[0].CacheRead != prefix || o.tiers[0] != "" || warms != 1 {
		t.Fatalf("the owner booked %+v at %v after %d keep-alives", o.accounted, o.tiers, warms)
	}
	if w == nil || !w.Guaranteed.After(written.Add(5*time.Minute)) || w.Guaranteed.After(o.replays[0].at.Add(5*time.Minute)) {
		t.Fatalf("the keep-alive did not move the entry on from its send: %+v", w)
	}
}

// What can never be kept warm is never armed, each for its reason, and nothing goes out
func TestArmRefusesWhatCanNeverBeKeptWarm(t *testing.T) {
	now := time.Now()
	usage := provider.Usage{Input: tail, CacheWrite: prefix, Output: 10}
	for _, c := range []struct {
		name   string
		change func(h *Host, sent *provider.Sent, pace *Pace, response **provider.Response)
		reason string
	}{
		{"no copy of the request", func(_ *Host, sent *provider.Sent, _ *Pace, _ **provider.Response) { sent.Body = nil },
			"the wire keeps no copy of the request to send again"},
		{"a session its parent keeps warm", func(_ *Host, _ *provider.Sent, pace *Pace, _ **provider.Response) { pace.Skip = true },
			"the parent agent keeps this prefix warm"},
		{"prompt caching off", func(h *Host, _ *provider.Sent, _ *Pace, _ **provider.Response) {
			if err := h.cfg.Set(transportconfig.PromptCacheTTL, transportconfig.CacheOff); err != nil {
				panic(err)
			}
		}, "prompt caching disabled"},
		{"a markers-only wire without markers", func(_ *Host, sent *provider.Sent, _ *Pace, _ **provider.Response) {
			sent.Mode, sent.Attempt.Marked = provider.ModeAnthropicMessages, false
		}, "request carries no cache markers"},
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
				t.Fatalf("a keep-alive was armed or sent: %d", o.sent())
			}
		})
	}
	// A clock that guarantees nothing, a prefix below the cacheable minimum and a route with no cache price are never warmed: a missing
	// cache price never reads as free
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
		t.Fatalf("%d keep-alives went out", o.sent())
	}
}

// A user message's idle stretch gets Budget keep-alives: past them the budget ends at the moment the next one would have gone, which the
// compaction edge decides at, and a new user message opens a new budget
func TestAnIdleStretchGetsThreeKeepAlives(t *testing.T) {
	h, o := warming(t)
	c := h.Chat("s1")
	armed(t, c, o.route, time.Now(), Pace{})
	o.answer(hit(), hit(), hit(), hit())
	for i := 1; i <= Budget; i++ {
		if !fire(c) || o.sent() != i {
			t.Fatalf("keep-alive %d was not sent: %d sent", i, o.sent())
		}
	}
	fire(c)
	if o.sent() != Budget {
		t.Fatalf("%d keep-alives went out on a budget of %d", o.sent(), Budget)
	}
	inactive(t, c, "warm budget spent")
	c.mu.Lock()
	ended := c.spent
	c.mu.Unlock()
	if ended == nil {
		t.Fatal("the ended budget left no moment for the edge")
	}
	size := Size{Enabled: true, Threshold: 100_000, Context: 80_000}
	if edge := c.Decision(false, ended.due, size, Pace{}); edge.Compact != due || edge.Action != Compact {
		t.Fatalf("at the moment the budget ended the edge is %+v", edge)
	}
	// The same turn draws on the ended budget, and a new user message opens a new one
	armed(t, c, o.route, time.Now(), Pace{})
	inactive(t, c, "warm budget spent this turn")
	sent := turnSent(o.route, time.Now())
	usage := provider.Usage{Input: tail, CacheWrite: prefix}
	c.FoldReply(Fold{Usage: usage, Route: o.route, Sent: sent})
	c.Arm(sent, &provider.Response{Usage: &usage}, 2, Pace{})
	if s := c.Status(); s.State != "scheduled" {
		t.Fatalf("a new user message's keep-alives are %+v", s)
	}
}

// While a tool runs, keep-alives draw on the run's wait and not on the idle budget, and together they cost no more than the one rewrite
// they prevent (upstream ruling 3)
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
		t.Fatalf("%v tool-wait keep-alives at %v each against a rewrite of %v", sent, d.Warm, d.Miss)
	}
	inactive(t, c, "refreshes would cost more than the cache write they prevent")
	c.mu.Lock()
	used := c.budget.used
	c.mu.Unlock()
	if used != 0 {
		t.Fatalf("the tool wait used %d of the idle budget", used)
	}
}

// Two real misses in a row, nothing read back, end keep-alives for the session on the route, remembered for a chat made again for the
// session; one stray miss is sent again, and its cost does not count against the rewrite (upstream ruling 2)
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
		t.Fatalf("after one miss the streak is %v, the budget spent %v and used %d", streak, spent, used)
	}
	if s := c.Status(); s.State != "scheduled" {
		t.Fatalf("one stray miss stopped the keep-alives: %+v", s)
	}
	fire(c)
	inactive(t, c, missedPrefix)
	if !c.Disabled() {
		t.Fatal("two real misses did not end keep-alives for the session")
	}
	armed(t, c, o.route, time.Now(), Pace{})
	inactive(t, c, warmingDisabled)
	h.Drop("s1")
	again := h.Chat("s1")
	if !again.Disabled() {
		t.Fatal("a chat made again for the session forgot its miss")
	}
	// Another route is warmed afresh, and a reset forgets the miss
	other := acmeRoute("acme/fast-1")
	other.BaseURL = "https://eu.api.acme.test/v1"
	o.mu.Lock()
	o.route = other
	o.mu.Unlock()
	if again.Disabled() {
		t.Fatal("a miss on one route disables another")
	}
	o.mu.Lock()
	o.route = acmeRoute("acme/fast-1")
	o.mu.Unlock()
	again.Reset()
	if again.Disabled() {
		t.Fatal("a reset kept the miss")
	}
	if o.sent() != 2 {
		t.Fatalf("%d keep-alives went out", o.sent())
	}
}

// A miss that still read the stable prefix back, or that another upstream served, is routing and no real miss: only three misses of any
// kind in a row end keep-alives, and a hit clears the streak
func TestPartialReadsAndUpstreamSwitchesAreNoRealMisses(t *testing.T) {
	h, o := warming(t)
	c := h.Chat("s1")
	armed(t, c, o.route, time.Now(), Pace{})
	// A reply that wrote no more than it read is a hit: an automatic cache writes the few tokens past its last block
	o.answer(missed(prefix/5, "up-1"), missed(0, "up-2"), missed(prefix/2, ""), missed(prefix/5, ""), missed(prefix/5, ""))
	fire(c)
	fire(c)
	c.mu.Lock()
	streak := c.streak
	c.mu.Unlock()
	if streak != [2]int{0, 2} || c.Disabled() {
		t.Fatalf("a partial read and an upstream switch give the streak %v", streak)
	}
	fire(c)
	c.mu.Lock()
	streak = c.streak
	c.mu.Unlock()
	if streak != [2]int{} {
		t.Fatalf("a hit leaves the streak %v", streak)
	}
	// A new user message for a fresh budget, then three partial reads in a row
	sent := turnSent(o.route, time.Now())
	usage := provider.Usage{Input: tail, CacheWrite: prefix}
	c.FoldReply(Fold{Usage: usage, Route: o.route, Sent: sent})
	c.Arm(sent, &provider.Response{Usage: &usage}, 2, Pace{})
	o.answer(missed(prefix/5, ""))
	fire(c)
	fire(c)
	if c.Disabled() {
		t.Fatal("two partial reads ended keep-alives")
	}
	fire(c)
	if !c.Disabled() {
		t.Fatal("three misses of any kind in a row did not end keep-alives")
	}
}

// A keep-alive the wire could not send at a small cap spent nothing: its reservation comes back and the run stops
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
		t.Fatalf("an unsent keep-alive left %d used and %v spent", used, spent)
	}
	inactive(t, c, "warm request failed: ")
	// Any other failure went out, and stays counted
	armed(t, c, o.route, time.Now(), Pace{})
	o.answer(answer{err: errors.New("The provider stalled.")})
	fire(c)
	c.mu.Lock()
	used = c.budget.used
	c.mu.Unlock()
	if used != 1 {
		t.Fatalf("a failed keep-alive that went out left %d used", used)
	}
}

// A chat dropped while its keep-alive is on the wire books the reply but changes nothing: its clock, the owner's state and the queue stay
// as they were, and nothing more goes out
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
		t.Fatalf("the reply of a dropped chat was booked %d times and told %d times", accounted, changed)
	}
	if after := c.Window(time.Now(), o.Witness("s1")); !after.Guaranteed.Equal(before.Guaranteed) {
		t.Fatalf("the dropped chat's clock moved from %v to %v", before.Guaranteed, after.Guaranteed)
	}
	if fire(c) || o.sent() != 1 {
		t.Fatalf("a dropped chat sent %d keep-alives", o.sent())
	}
	h.timers.Lock()
	queued := len(h.queue)
	h.timers.Unlock()
	if queued != 0 {
		t.Fatalf("a dropped chat left %d actions queued", queued)
	}
}

// Nothing goes out after Cancel, or after the end of a turn at a machine's pace; a person's chat keeps warming while idle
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
		t.Fatalf("%d keep-alives went out after a stop", o.sent())
	}

	sent := turnSent(o.route, time.Now())
	usage := provider.Usage{Input: tail, CacheWrite: prefix}
	c.FoldReply(Fold{Usage: usage, Route: o.route, Sent: sent})
	c.Arm(sent, &provider.Response{Usage: &usage}, 2, Pace{})
	c.EndTurn()
	if !fire(c) || o.sent() != 1 {
		t.Fatalf("a person's idle chat stopped warming at the end of its turn: %d sent", o.sent())
	}
	// A new request of the turn loop ends the keep-alives armed before it, and a change of the prompt stops one about to go
	r = held(c)
	c.ArmInFlight(turnSent(o.route, time.Now()), 3)
	c.refresh(h.ctx, r)
	o.mu.Lock()
	o.generation++
	o.mu.Unlock()
	fire(c)
	if o.sent() != 1 {
		t.Fatalf("%d keep-alives went out for a replaced run or a changed prompt", o.sent())
	}
}

// A request going out keeps its own entry warm while its reply generates, from its send at the tier its markers declare; an automatic cache
// must have proven itself on the clock first
func TestArmInFlightKeepsTheRequestOnTheWireWarm(t *testing.T) {
	h, o := warming(t)
	c := h.Chat("s1")
	sent := turnSent(o.route, time.Now())
	c.ArmInFlight(sent, 1)
	s := c.Status()
	if s.State != "scheduled" || s.Next.Sub(sent.At) != 250*time.Second {
		t.Fatalf("a marked request in flight is %+v", s)
	}
	automatic := turnSent(o.route, time.Now())
	automatic.Attempt = provider.Attempt{}
	fresh := h.Chat("s2")
	fresh.ArmInFlight(automatic, 1)
	inactive(t, fresh, "no cache window to keep warm (no markers, nothing proven)")
	// Its keep-alives draw on the wait, not on the idle budget
	o.answer(hit())
	fire(c)
	c.mu.Lock()
	toolWarms, used := 0, 0
	if c.run != nil {
		toolWarms, used = c.run.toolWarms, c.run.budget.used
	}
	c.mu.Unlock()
	if toolWarms != 1 || used != 0 {
		t.Fatalf("a keep-alive in flight counted %d waits and %d idle", toolWarms, used)
	}
}
