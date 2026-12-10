package promptcache

import (
	"strings"
	"testing"
	"time"

	promptcacheconfig "github.com/nickheyer/icebath/v2/internal/promptcache/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// A chat of the host whose turn wrote the prefix at 5m when sent, armed in turn 1 with keep-alives off, so its budget ends at once and
// the edge decides at the moment its first keep-alive would have gone out. The moment it returns
func endedBudget(t *testing.T, h *Host, o *fakeOwner, session string, at time.Time) time.Time {
	t.Helper()
	if err := h.cfg.Set(promptcacheconfig.KeepWarm, false); err != nil {
		t.Fatal(err)
	}
	c := h.Chat(session)
	armed(t, c, o.route, at, Pace{})
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.spent == nil {
		t.Fatal("the ended budget left no moment for the edge")
	}
	return c.spent.due
}

// A context big enough and grown enough for the edge to compact it
var big = Size{Enabled: true, Threshold: 100_000, Context: 80_000}

func edgeIs(t *testing.T, got Edge, compact, offload, action string) {
	t.Helper()
	if got.Compact != compact || got.Offload != offload || got.Action != action {
		t.Fatalf("the edge is %+v, want compact %q, offload %q and action %q", got, compact, offload, action)
	}
}

// The compaction edge opens once the budget ended, at its moment, on a person's chat whose context is at least half the threshold and grew,
// on a proven or declared window of the prompt the budget ended on; each other case names why not (upstream test_loop.py)
func TestTheCompactionEdgeSaysWhyItIsOrIsNotDue(t *testing.T) {
	h, o := warming(t)
	fresh := h.Chat("fresh")
	sent := turnSent(o.route, time.Now())
	fresh.FoldReply(Fold{Usage: provider.Usage{Input: tail, CacheWrite: prefix}, Route: o.route, Sent: sent})
	edgeIs(t, fresh.Decision(false, time.Now(), big, Pace{}), "budget_not_spent", "not_cold", "")

	moment := endedBudget(t, h, o, "s1", time.Now())
	c := h.Chat("s1")
	edgeIs(t, c.Decision(false, moment.Add(-time.Second), big, Pace{}), "not_yet", "not_cold", "")
	edgeIs(t, c.Decision(false, moment, big, Pace{}), due, "compaction_due", Compact)
	for _, x := range []struct {
		name   string
		size   Size
		pace   Pace
		reason string
	}{
		{"compression off", Size{Threshold: 100_000, Context: 80_000}, Pace{}, "disabled"},
		{"a runtime that keeps its own context", Size{Enabled: true, Holder: true, Threshold: 100_000, Context: 80_000}, Pace{}, "runtime_context"},
		{"a subagent", big, Pace{Delegate: true}, "machine_paced"},
		{"a run of one task", big, Pace{Finite: true}, "machine_paced"},
		{"a session its parent keeps warm", big, Pace{Skip: true}, "machine_paced"},
		{"a small context", Size{Enabled: true, Threshold: 100_000, Context: 49_999}, Pace{}, "small_context"},
		{"no threshold", Size{Enabled: true, Context: 80_000}, Pace{}, "small_context"},
		{"a compressor holding off", Size{Enabled: true, Threshold: 100_000, Context: 80_000, Blocked: "cooling_down"}, Pace{}, "cooling_down"},
		{"no growth since the last compaction", Size{Enabled: true, Threshold: 100_000, Context: 80_000, Rough: 52_000, Baseline: 50_000,
			Floor: 5_000}, Pace{}, "no_growth"},
	} {
		if got := c.Decision(false, moment, x.size, x.pace); got.Compact != x.reason || got.Action == Compact {
			t.Errorf("for %s the edge is %+v, want %q", x.name, got, x.reason)
		}
	}
	grown := Size{Enabled: true, Threshold: 100_000, Context: 80_000, Rough: 56_000, Baseline: 50_000, Floor: 5_000}
	edgeIs(t, c.Decision(false, moment, grown, Pace{}), due, "compaction_due", Compact)

	// A rewrite the clock does not see makes the prompt another, and a compaction the clock sees leaves no proven window
	o.mu.Lock()
	o.rewrites++
	o.mu.Unlock()
	if got := c.Decision(false, moment, big, Pace{}); got.Compact != "context_changed" {
		t.Fatalf("after a rewrite the edge is %+v", got)
	}
	o.mu.Lock()
	o.rewrites--
	o.generation++
	o.mu.Unlock()
	if got := c.Decision(false, moment, big, Pace{}); got.Compact != "window_not_proven" {
		t.Fatalf("after a compaction the edge is %+v", got)
	}
}

// Claim latches each edge once per idle stretch: a compaction takes the ended budget, an offload marks the stretch, and a new user message
// opens a new stretch
func TestClaimLatchesEachEdgeOncePerStretch(t *testing.T) {
	h, o := warming(t)
	start := time.Now()
	moment := endedBudget(t, h, o, "s1", start)
	c := h.Chat("s1")
	if got := c.Claim(false, moment, big, Pace{}); got != Compact {
		t.Fatalf("the claim at the moment the budget ended is %q", got)
	}
	edgeIs(t, c.Decision(false, moment.Add(10*time.Second), big, Pace{}), "compacted_this_stretch", "not_cold", "")
	cold := start.Add(5 * time.Minute)
	edgeIs(t, c.Decision(false, cold, big, Pace{}), "compacted_this_stretch", due, Offload)
	if got := c.Claim(false, cold, big, Pace{}); got != Offload {
		t.Fatalf("the claim once the cache is cold is %q", got)
	}
	edgeIs(t, c.Decision(false, cold.Add(time.Hour), big, Pace{}), "compacted_this_stretch", "offloaded_this_stretch", "")
	if got := c.Claim(false, cold.Add(time.Hour), big, Pace{}); got != "" {
		t.Fatalf("a second claim in the stretch is %q", got)
	}
	// Compression off never offloads either
	if got := c.Decision(false, cold, Size{}, Pace{}); got.Offload != "offloaded_this_stretch" {
		t.Fatalf("the offload latch is lost: %+v", got)
	}
	// A new user message opens a new stretch
	sent := turnSent(o.route, time.Now())
	usage := provider.Usage{Input: tail, CacheWrite: prefix}
	c.FoldReply(Fold{Usage: usage, Route: o.route, Sent: sent})
	c.Arm(sent, &provider.Response{Usage: &usage}, 2, Pace{})
	if got := c.Decision(false, time.Now().Add(6*time.Minute), Size{Threshold: 100_000, Context: 80_000}, Pace{}); got.Offload != "disabled" {
		t.Fatalf("a new stretch with compression off offloads: %+v", got)
	}
	if got := c.Decision(false, time.Now().Add(6*time.Minute), big, Pace{}); got.Compact != due || got.Action != Compact {
		t.Fatalf("a new user message kept the latches: %+v", got)
	}
}

// At a release a live keep-alive's budget ends now: the edge compacts at once, the keep-alives stop first, and an armed keep-alive holds
// the offload off
func TestAReleaseCompactsAtOnceAndEndsTheKeepAlives(t *testing.T) {
	h, o := warming(t)
	c := h.Chat("s1")
	armed(t, c, o.route, time.Now(), Pace{})
	edgeIs(t, c.Decision(false, time.Now(), big, Pace{}), "budget_not_spent", "still_warming", "")
	edgeIs(t, c.Decision(true, time.Now(), big, Pace{}), due, "compaction_due", Compact)
	if got := c.Claim(true, time.Now(), big, Pace{}); got != Compact {
		t.Fatalf("the claim at a release is %q", got)
	}
	inactive(t, c, "owner releasing the agent: compacting first")
	if got := c.Decision(true, time.Now(), big, Pace{}); got.Compact != "compacted_this_stretch" {
		t.Fatalf("a second release finds %+v", got)
	}
	small := h.Chat("s2")
	armed(t, small, o.route, time.Now(), Pace{})
	if got := small.Decision(true, time.Now(), Size{Enabled: true, Threshold: 100_000, Context: 10_000}, Pace{}); got.Compact != "small_context" {
		t.Fatalf("a small chat's release finds %+v", got)
	}
}

// The host's one scheduler offers each edge at its moment: the owner is told to offload once a proven window ends with no keep-alive
// armed, and to compact at the moment an ended budget's next keep-alive would have gone out
func TestTheEdgeFiresAtItsMomentThroughTheOwner(t *testing.T) {
	h, o := warming(t)
	o.acted = make(chan string, 4)
	c := h.Chat("s1")
	written := time.Now().Add(-5*time.Minute + 30*time.Millisecond)
	c.FoldReply(Fold{Usage: provider.Usage{Input: tail, CacheWrite: prefix}, Route: o.route, Sent: turnSent(o.route, written)})
	if got := arrives(t, "the offer of the window's end", o.acted); got != "s1 "+Offload {
		t.Fatalf("at the window's end the owner was told %q", got)
	}
	second := time.Now().Add(-250*time.Second + 30*time.Millisecond)
	endedBudget(t, h, o, "s2", second)
	if got := arrives(t, "the offer of the ended budget's moment", o.acted); got != "s2 "+Compact {
		t.Fatalf("at the ended budget's moment the owner was told %q", got)
	}
	// A moment once offered is not queued again in the turn: the first chat keeps no entry, and the second one's next entry is the end
	// of its window, not the moment just offered
	edgeOf := func(c *Chat) *ticket {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.edge
	}
	s2 := h.Chat("s2")
	eventually(t, "the edge entries planned again after the offers", func() bool {
		next := edgeOf(s2)
		return edgeOf(c) == nil && next != nil && next.when.Equal(second.Add(5*time.Minute))
	})
	if len(o.acted) != 0 {
		t.Fatalf("an edge was offered twice: %q", <-o.acted)
	}
}

// Under the automatic duration a person's chat that picks 1h starts on 5m and moves to 1h at its first pause past the 5m entry, kept for the
// session; a pinned tier, a machine's pace, a warm entry and a short pause never move it (upstream tier.py)
func TestTheAdaptiveTierMovesTo1hAtTheFirstPausePast5m(t *testing.T) {
	h, o := warming(t)
	c := h.Chat("s1")
	c.StartTier(true, "1h")
	if c.Tier() != "5m" || !c.Pending() {
		t.Fatalf("an automatic 1h pick starts on %q, pending %v", c.Tier(), c.Pending())
	}
	if got := c.Upgrade(time.Now(), Pace{}); got != "5m" {
		t.Fatalf("a chat that never touched a cache moved to %q", got)
	}
	now := time.Now()
	write := provider.Usage{Input: tail, CacheWrite: prefix}
	c.FoldReply(Fold{Usage: write, Route: o.route, Sent: turnSent(o.route, now.Add(-200*time.Second))})
	if got := c.Upgrade(now, Pace{}); got != "5m" {
		t.Fatalf("a warm 5m entry moved the chat to %q", got)
	}
	c.FoldReply(Fold{Usage: write, Route: o.route, Sent: turnSent(o.route, now.Add(-310*time.Second))})
	c.mu.Lock()
	c.inFlight = now.Add(-100 * time.Second)
	c.mu.Unlock()
	if got := c.Upgrade(now, Pace{}); got != "5m" {
		t.Fatalf("a pause a keep-alive covered moved the chat to %q", got)
	}
	c.mu.Lock()
	c.inFlight = time.Time{}
	c.mu.Unlock()
	if got := c.Upgrade(now, Pace{Finite: true}); got != "5m" {
		t.Fatalf("a run of one task moved to %q", got)
	}
	if got := c.Upgrade(now, Pace{}); got != "1h" || c.Pending() {
		t.Fatalf("the first pause past 5m gives %q, pending %v", got, c.Pending())
	}
	c.StartTier(true, "1h")
	if c.Tier() != "1h" {
		t.Fatalf("a chat that moved went back to %q", c.Tier())
	}
	// The session is remembered: a chat made again for it, or the session a compaction continued it in, asks for 1h at its next turn
	h.Drop("s1")
	again := h.Chat("s1")
	again.StartTier(true, "1h")
	if got := again.Upgrade(time.Now(), Pace{}); got != "1h" {
		t.Fatalf("a chat made again for the session asks for %q", got)
	}
	h.Carry("s1", "s1-next")
	moved := h.Chat("s1-next")
	moved.StartTier(true, "1h")
	if got := moved.Upgrade(time.Now(), Pace{}); got != "1h" {
		t.Fatalf("the session a compaction continued in asks for %q", got)
	}
	// A reset starts it on 5m again and forgets it
	moved.Reset()
	if moved.Tier() != "5m" || !moved.Pending() {
		t.Fatalf("a reset chat asks for %q", moved.Tier())
	}
	// A pinned tier and a pick of 5m never move
	pinned := h.Chat("pinned")
	pinned.StartTier(false, "1h")
	if pinned.Tier() != "1h" || pinned.Pending() {
		t.Fatalf("a pinned 1h asks for %q, pending %v", pinned.Tier(), pinned.Pending())
	}
	short := h.Chat("short")
	short.StartTier(true, "5m")
	short.FoldReply(Fold{Usage: write, Route: o.route, Sent: turnSent(o.route, now.Add(-time.Hour))})
	if got := short.Upgrade(now, Pace{}); got != "5m" {
		t.Fatalf("an automatic 5m pick moved to %q", got)
	}
}

// A session whose stored clock was last written by a 1h request asks for 1h at once, and a compaction at the edge of this stretch is a
// pause past the 5m entry
func TestTheTierFollowsTheStoredClockAndAnEdgeCompaction(t *testing.T) {
	h, o := warming(t)
	c := h.Chat("s1")
	c.StartTier(true, "1h")
	sent := turnSent(o.route, time.Now())
	sent.Attempt.Marker = "1h"
	c.FoldReply(Fold{Usage: provider.Usage{Input: tail, CacheWrite: prefix}, Route: o.route, Sent: sent})
	if got := c.Upgrade(time.Now(), Pace{}); got != "1h" {
		t.Fatalf("a clock written by a 1h request leaves the chat on %q", got)
	}
	moment := endedBudget(t, h, o, "s2", time.Now())
	edge := h.Chat("s2")
	edge.StartTier(true, "1h")
	if got := edge.Claim(false, moment, big, Pace{}); got != Compact {
		t.Fatalf("the claim is %q", got)
	}
	o.mu.Lock()
	o.generation++
	o.mu.Unlock()
	if got := edge.Upgrade(time.Now(), Pace{}); got != "1h" {
		t.Fatalf("an edge compaction leaves the chat on %q", got)
	}
}

// A request in flight keeps the entry it writes or reads from its send: markers declare the tier, clamped to the ceiling; an automatic
// cache must have proven itself first; an unknown tier keeps nothing
func TestTheInFlightWindowStartsAtTheSend(t *testing.T) {
	t.Parallel()
	sent := time.Unix(1_700_000_000, 0)
	now := sent.Add(time.Second)
	marked := &provider.Sent{At: sent, Attempt: provider.Attempt{Marked: true, Marker: "1h"}}
	if got, ok := inFlightWindow(nil, marked, "", now); !ok || got.tier != "1h" || got.life != time.Hour || !got.until.Equal(sent.Add(time.Hour)) {
		t.Fatalf("a marked request keeps %+v, %v", got, ok)
	}
	if got, ok := inFlightWindow(nil, marked, "5m", now); !ok || got.tier != "5m" || !got.until.Equal(sent.Add(5*time.Minute)) {
		t.Fatalf("a marked request under a 5m ceiling keeps %+v, %v", got, ok)
	}
	unsent := &provider.Sent{Attempt: provider.Attempt{Marked: true, Marker: "5m"}}
	if got, ok := inFlightWindow(nil, unsent, "", now); !ok || !got.until.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("a request with no send time keeps %+v, %v", got, ok)
	}
	automatic := &provider.Sent{At: sent}
	if _, ok := inFlightWindow(nil, automatic, "", now); ok {
		t.Fatal("an automatic cache that proved nothing is kept")
	}
	proven := &Window{Confidence: Proven, Tier: "12h"}
	if got, ok := inFlightWindow(proven, automatic, "", now); !ok || got.tier != "30m" {
		t.Fatalf("an automatic cache on a proven window keeps %+v, %v", got, ok)
	}
	if _, ok := inFlightWindow(&Window{Confidence: Assumed, Tier: "5m"}, automatic, "", now); ok {
		t.Fatal("an assumed window keeps an automatic cache")
	}
}

// The tokens a request's cache holds once sent, and those billed as input on every replay: through the last marked message, the rest
// after it; the whole prompt for an automatic cache; inside the envelope a native wire wraps it in
func TestSplitCutsThePromptAtTheLastMarker(t *testing.T) {
	t.Parallel()
	words := strings.Repeat("word ", 400)
	body := func(marked int) []byte {
		messages := ""
		for i := range 3 {
			if i > 0 {
				messages += ","
			}
			content := `"` + words + `"`
			if i == marked {
				content = `[{"type":"text","text":"` + words + `","cache_control":{"type":"ephemeral"}}]`
			}
			messages += `{"role":"user","content":` + content + `}`
		}
		return []byte(`{"system":"` + words + `","messages":[` + messages + `]}`)
	}
	whole, none := Split(&provider.Sent{Body: body(-1)}, provider.ImageTokens)
	if whole <= 0 || none != 0 {
		t.Fatalf("an automatic cache holds %d and bills %d", whole, none)
	}
	cached, uncached := Split(&provider.Sent{Body: body(0)}, provider.ImageTokens)
	if cached <= 0 || uncached <= 0 || cached >= whole || uncached >= whole {
		t.Fatalf("a marker on the first message holds %d and bills %d of %d", cached, uncached, whole)
	}
	if last, rest := Split(&provider.Sent{Body: body(2)}, provider.ImageTokens); rest != 0 || last <= cached {
		t.Fatalf("a marker on the last message holds %d and bills %d", last, rest)
	}
	head := []byte(`{"system":[{"type":"text","text":"` + words + `","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"` +
		words + `"}]}`)
	if held, billed := Split(&provider.Sent{Body: head}, provider.ImageTokens); held <= 0 || billed <= 0 {
		t.Fatalf("a marker on the system prompt holds %d and bills %d", held, billed)
	}
	wrapped := []byte(`{"project":"p","request":` + string(body(-1)) + `}`)
	if inner, _ := Split(&provider.Sent{Body: wrapped, Mode: provider.ModeGeminiNative}, provider.ImageTokens); inner != whole {
		t.Fatalf("the native envelope holds %d, the request inside it %d", inner, whole)
	}
}

// The route store learns from two sessions: a cache that never reads back, one that writes the prefix again on every hit, and a lifetime
// shorter than the tier, too short to warm under a minute; one session, a first write and a routine hit teach nothing
func TestTheRouteStoreLearnsFromTwoSessions(t *testing.T) {
	h, _ := warming(t)
	routes, route, now := h.routes, acmeRoute("acme/fast-1"), time.Now()
	observe := func(o Observation) {
		o.Route, o.Now = route, now
		routes.Observe(o)
	}
	rule := func(explicit bool) string { return routes.Rule(route, explicit, 5*time.Minute, now) }
	observe(Observation{Explicit: true, Write: prefix, Session: "a"})
	if rule(true) != "" || routes.store() != nil && len(routes.store()) != 0 {
		t.Fatalf("a first write taught %q", rule(true))
	}
	for range 2 {
		observe(Observation{Explicit: true, Write: prefix, Known: true, Gap: time.Minute, Tier: 5 * time.Minute, Session: "a"})
	}
	if rule(true) != "" {
		t.Fatalf("misses of one session taught %q", rule(true))
	}
	observe(Observation{Explicit: true, Write: prefix, Known: true, Gap: time.Minute, Tier: 5 * time.Minute, Session: "b"})
	if rule(true) != RuleNoCache || routes.WarmingRule(route, true, 5*time.Minute, now) != RuleNoCache {
		t.Fatalf("misses of two sessions with no read taught %q", rule(true))
	}
	// An unmarked request stays without a cache until its automatic cache reads back
	if got := routes.WarmingRule(route, false, 30*time.Minute, now); got != RuleNoCache {
		t.Fatalf("an unmarked request on a route whose markers never read gives %q", got)
	}
	observe(Observation{Read: prefix, Session: "a"})
	if got := routes.WarmingRule(route, false, 30*time.Minute, now); got != "" {
		t.Fatalf("an automatic cache that read back gives %q", got)
	}

	// Write on hit: a keep-alive that reads the prefix and writes it again, from two sessions
	rewrite := acmeRoute("acme/rewrite-1")
	for _, session := range []string{"a", "b"} {
		routes.Observe(Observation{Route: rewrite, Explicit: true, Read: prefix, Write: prefix, Replay: true, Known: true, Gap: time.Minute,
			Tier: 5 * time.Minute, Session: session, Now: now})
	}
	if got := routes.Rule(rewrite, true, 5*time.Minute, now); got != RuleWriteOnHit {
		t.Fatalf("hits that write again from two sessions give %q", got)
	}

	// A lifetime: hits up to 100s, misses at 200s and 240s from two sessions under a 5m tier
	short := acmeRoute("acme/short-1")
	at := func(o Observation) {
		o.Route, o.Explicit, o.Known, o.Tier, o.Now = short, true, true, 5*time.Minute, now
		routes.Observe(o)
	}
	at(Observation{Read: prefix, Gap: 100 * time.Second, Session: "a"})
	at(Observation{Write: prefix, Gap: 240 * time.Second, Session: "a"})
	at(Observation{Write: prefix, Gap: 200 * time.Second, Session: "b"})
	got := routes.Rule(short, true, 5*time.Minute, now)
	if life, ok := RuleLife(got); !ok || life != 200*time.Second || DisplayRule(got) != RuleShortLived {
		t.Fatalf("misses past the longest hit give %q", got)
	}
	if learned, rule, ok := h.learned(short, true, span{until: now.Add(5 * time.Minute), life: 5 * time.Minute, tier: "5m"}, now); !ok ||
		learned.life != 200*time.Second || !learned.until.Equal(now.Add(200*time.Second)) || rule != got {
		t.Fatalf("the learned lifetime shortens the entry to %+v, %q, %v", learned, rule, ok)
	}
	if _, rule, ok := h.learned(route, true, span{until: now.Add(5 * time.Minute), life: 5 * time.Minute, tier: "5m"}, now); ok ||
		rule != RuleNoCache {
		t.Fatalf("a route that never reads back is warmed: %q, %v", rule, ok)
	}
	tiny := acmeRoute("acme/tiny-1")
	for _, o := range []Observation{{Read: prefix, Gap: 10 * time.Second, Session: "a"}, {Write: prefix, Gap: 50 * time.Second, Session: "a"},
		{Write: prefix, Gap: 60 * time.Second, Session: "b"}} {
		o.Route, o.Explicit, o.Known, o.Tier, o.Now = tiny, true, true, 5*time.Minute, now
		routes.Observe(o)
	}
	if got := routes.Rule(tiny, true, 5*time.Minute, now); got != RuleShortLived {
		t.Fatalf("a lifetime under a minute's warming gives %q", got)
	}
	for _, text := range []string{RuleNoCache, "lifetime:", "lifetime:-5", "lifetime:abc", "lifetime:+Inf"} {
		if _, ok := RuleLife(text); ok {
			t.Errorf("%q has a lifetime", text)
		}
	}
	// A routine hit after enough reads changes nothing in the store
	for _, session := range []string{"a", "b"} {
		at(Observation{Read: prefix, Gap: 100 * time.Second, Session: session})
	}
	before := routes.store()[KeyOf(short, true)].Samples
	at(Observation{Read: prefix, Gap: 90 * time.Second, Session: "a"})
	if after := routes.store()[KeyOf(short, true)].Samples; after != before {
		t.Fatalf("a routine hit was written: %d samples became %d", before, after)
	}
}

// The context line names the state of the window: warm with the time left, maybe warm until its estimated end, expired and how long ago,
// unknown and why, nothing for no cache
func TestTheContextLineNamesTheWindowsState(t *testing.T) {
	t.Parallel()
	refreshed := time.Unix(1_700_000_000, 0)
	w := &Window{Guaranteed: refreshed.Add(time.Hour), Estimated: refreshed.Add(time.Hour), Refreshed: refreshed, Tier: "1h", Confidence: Proven}
	for _, c := range []struct {
		now  time.Time
		want string
	}{
		{refreshed.Add(48 * time.Second), "Prompt cache: warm until " + w.Guaranteed.Local().Format("15:04") + " (59m 12s left; 1h, proven)."},
		{refreshed.Add(75 * time.Minute), "Prompt cache: expired 15m ago (1h, proven), so the next message processes the whole prompt again."},
	} {
		if got := Line(w, LineExtras{}, c.now); got != c.want {
			t.Errorf("at %s the line is %q, want %q", c.now.Sub(refreshed), got, c.want)
		}
	}
	mixed := &Window{Guaranteed: refreshed.Add(5 * time.Minute), Estimated: refreshed.Add(time.Hour), Tier: "5m", Confidence: Proven}
	if got := Line(mixed, LineExtras{}, refreshed.Add(10*time.Minute)); !strings.HasPrefix(got, "Prompt cache: may still be warm until ") ||
		!strings.Contains(got, "at most 50m more") {
		t.Fatalf("past the guaranteed end the line is %q", got)
	}
	for reason, says := range map[string]string{reasonCompacted: "changed since", reasonRouteChanged: "changed since", reasonRotated: "changed since",
		ReasonRuntime: "sets its own cache options", reasonStorage: "could not be read", "": "does not publish"} {
		if got := Line(&Window{Confidence: Unsure, Reason: reason}, LineExtras{}, refreshed); !strings.Contains(got, "unknown (") ||
			!strings.Contains(got, says) {
			t.Errorf("for %q the line is %q", reason, got)
		}
	}
	if Line(nil, LineExtras{Pending: true}, refreshed) != "" {
		t.Fatal("a session that never touched a cache has a line")
	}
	if got := Line(w, LineExtras{Pending: true, Learned: RuleShortLived, WarmingOff: true}, refreshed); !strings.Contains(got, "then 1h") ||
		!strings.Contains(got, "Learned: short-lived.") || !strings.Contains(got, "Keep-alives: off") {
		t.Fatalf("the extras read %q", got)
	}
	if got := UsageLine(refreshed.Add(90*time.Second), Live, refreshed); !strings.Contains(got, "live, 1m 30s left") {
		t.Fatalf("a live usage line reads %q", got)
	}
	for _, c := range []struct {
		until time.Time
		state State
	}{{refreshed, Live}, {time.Time{}, Gone}} {
		if got := UsageLine(c.until, c.state, refreshed); !strings.HasPrefix(got, "Prompt cache: cold") {
			t.Errorf("an ended or gone cache reads %q", got)
		}
	}
	if UsageLine(time.Time{}, Unknown, refreshed) != "" {
		t.Fatal("an unknown cache has a usage line")
	}
	for d, want := range map[time.Duration]string{59 * time.Second: "<1m", 2*time.Minute + 59*time.Second: "2m", time.Hour: "1h",
		time.Hour + 5*time.Minute: "1h 5m"} {
		if got := TimeLeft(refreshed.Add(d), refreshed); got != want {
			t.Errorf("%s left reads %q, want %q", d, got, want)
		}
	}
	for d, want := range map[time.Duration]string{-time.Second: "0s", 59 * time.Second: "59s", 2 * time.Minute: "2m", 61 * time.Minute: "1h 1m",
		2 * time.Hour: "2h"} {
		if got := Duration(d); got != want {
			t.Errorf("%s reads %q, want %q", d, got, want)
		}
	}
}
