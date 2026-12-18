package promptcache

import (
	"strings"
	"testing"
	"time"

	promptcacheconfig "github.com/nickheyer/icebath/v2/internal/promptcache/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// endedBudget disables keep-alives, arms turn 1 on a 5m write, and returns the spent budget's edge check time.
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
		t.Fatal("expected spent budget edge timestamp")
	}
	return c.spent.due
}

// large is a context Size eligible for cache-edge compaction.
var large = Size{Enabled: true, Threshold: 100_000, Context: 80_000}

func edgeIs(t *testing.T, got Edge, compact, offload, action string) {
	t.Helper()
	if got.Compact != compact || got.Offload != offload || got.Action != action {
		t.Fatalf("edge = %+v, want compact=%q offload=%q action=%q", got, compact, offload, action)
	}
}

// Verify compaction edge triggers once the keep-alive budget expires and returns specific skip reasons otherwise.
func TestTheCompactionEdgeSaysWhyItIsOrIsNotDue(t *testing.T) {
	h, o := warming(t)
	fresh := h.Chat("fresh")
	sent := turnSent(o.route, time.Now())
	fresh.FoldReply(Fold{Usage: provider.Usage{Input: tail, CacheWrite: prefix}, Route: o.route, Sent: sent})
	edgeIs(t, fresh.Decision(false, time.Now(), large, Pace{}), "budget_not_spent", "not_cold", "")

	moment := endedBudget(t, h, o, "s1", time.Now())
	c := h.Chat("s1")
	edgeIs(t, c.Decision(false, moment.Add(-time.Second), large, Pace{}), "not_yet", "not_cold", "")
	edgeIs(t, c.Decision(false, moment, large, Pace{}), due, "compaction_due", Compact)
	for _, x := range []struct {
		name   string
		size   Size
		pace   Pace
		reason string
	}{
		{"compression off", Size{Threshold: 100_000, Context: 80_000}, Pace{}, "disabled"},
		{"runtime-managed context", Size{Enabled: true, Holder: true, Threshold: 100_000, Context: 80_000}, Pace{}, "runtime_context"},
		{"subagent", large, Pace{Delegate: true}, "machine_paced"},
		{"finite run", large, Pace{Finite: true}, "machine_paced"},
		{"parent-warmed session", large, Pace{Skip: true}, "machine_paced"},
		{"small context", Size{Enabled: true, Threshold: 100_000, Context: 49_999}, Pace{}, "small_context"},
		{"no threshold", Size{Enabled: true, Context: 80_000}, Pace{}, "small_context"},
		{"compressor cooling down", Size{Enabled: true, Threshold: 100_000, Context: 80_000, Blocked: "cooling_down"}, Pace{}, "cooling_down"},
		{"no growth since last compaction", Size{Enabled: true, Threshold: 100_000, Context: 80_000, Rough: 52_000, Baseline: 50_000,
			Floor: 5_000}, Pace{}, "no_growth"},
	} {
		if got := c.Decision(false, moment, x.size, x.pace); got.Compact != x.reason || got.Action == Compact {
			t.Errorf("%s: edge = %+v, want Compact=%q", x.name, got, x.reason)
		}
	}
	grown := Size{Enabled: true, Threshold: 100_000, Context: 80_000, Rough: 56_000, Baseline: 50_000, Floor: 5_000}
	edgeIs(t, c.Decision(false, moment, grown, Pace{}), due, "compaction_due", Compact)

	// Verify unseen rewrites report context_changed and generation bumps report window_not_proven.
	o.mu.Lock()
	o.rewrites++
	o.mu.Unlock()
	if got := c.Decision(false, moment, large, Pace{}); got.Compact != "context_changed" {
		t.Fatalf("after rewrite: edge = %+v, want context_changed", got)
	}
	o.mu.Lock()
	o.rewrites--
	o.generation++
	o.mu.Unlock()
	if got := c.Decision(false, moment, large, Pace{}); got.Compact != "window_not_proven" {
		t.Fatalf("after compaction: edge = %+v, want window_not_proven", got)
	}
}

// Verify Claim latches Compact and Offload once per idle stretch and resets on the next user turn.
func TestClaimLatchesEachEdgeOncePerStretch(t *testing.T) {
	h, o := warming(t)
	start := time.Now()
	moment := endedBudget(t, h, o, "s1", start)
	c := h.Chat("s1")
	if got := c.Claim(false, moment, large, Pace{}); got != Compact {
		t.Fatalf("Claim at budget end = %q, want %q", got, Compact)
	}
	edgeIs(t, c.Decision(false, moment.Add(10*time.Second), large, Pace{}), "compacted_this_stretch", "not_cold", "")
	cold := start.Add(5 * time.Minute)
	edgeIs(t, c.Decision(false, cold, large, Pace{}), "compacted_this_stretch", due, Offload)
	if got := c.Claim(false, cold, large, Pace{}); got != Offload {
		t.Fatalf("Claim when cold = %q, want %q", got, Offload)
	}
	edgeIs(t, c.Decision(false, cold.Add(time.Hour), large, Pace{}), "compacted_this_stretch", "offloaded_this_stretch", "")
	if got := c.Claim(false, cold.Add(time.Hour), large, Pace{}); got != "" {
		t.Fatalf("duplicate Claim in stretch = %q, want empty", got)
	}
	// Compression disabled still respects the offload latch.
	if got := c.Decision(false, cold, Size{}, Pace{}); got.Offload != "offloaded_this_stretch" {
		t.Fatalf("offload latch lost: %+v", got)
	}
	// A new user turn resets the stretch latches.
	sent := turnSent(o.route, time.Now())
	usage := provider.Usage{Input: tail, CacheWrite: prefix}
	c.FoldReply(Fold{Usage: usage, Route: o.route, Sent: sent})
	c.Arm(sent, &provider.Response{Usage: &usage}, 2, Pace{})
	if got := c.Decision(false, time.Now().Add(6*time.Minute), Size{Threshold: 100_000, Context: 80_000}, Pace{}); got.Offload != "disabled" {
		t.Fatalf("expected disabled offload on new stretch, got %+v", got)
	}
	if got := c.Decision(false, time.Now().Add(6*time.Minute), large, Pace{}); got.Compact != due || got.Action != Compact {
		t.Fatalf("new turn did not reset stretch latches: %+v", got)
	}
}

// Verify releasing an active chat ends the keep-alive budget immediately, stops warming, and triggers compaction.
func TestAReleaseCompactsAtOnceAndEndsTheKeepAlives(t *testing.T) {
	h, o := warming(t)
	c := h.Chat("s1")
	armed(t, c, o.route, time.Now(), Pace{})
	edgeIs(t, c.Decision(false, time.Now(), large, Pace{}), "budget_not_spent", "still_warming", "")
	edgeIs(t, c.Decision(true, time.Now(), large, Pace{}), due, "compaction_due", Compact)
	if got := c.Claim(true, time.Now(), large, Pace{}); got != Compact {
		t.Fatalf("Claim on release = %q, want %q", got, Compact)
	}
	inactive(t, c, "owner releasing session for compaction")
	if got := c.Decision(true, time.Now(), large, Pace{}); got.Compact != "compacted_this_stretch" {
		t.Fatalf("second release decision = %+v, want compacted_this_stretch", got)
	}
	small := h.Chat("s2")
	armed(t, small, o.route, time.Now(), Pace{})
	if got := small.Decision(true, time.Now(), Size{Enabled: true, Threshold: 100_000, Context: 10_000}, Pace{}); got.Compact != "small_context" {
		t.Fatalf("small context release decision = %+v, want small_context", got)
	}
}

// Verify the host scheduler invokes Owner.Act once for Offload on expiry and Compact at budget end.
func TestTheEdgeFiresAtItsMomentThroughTheOwner(t *testing.T) {
	h, o := warming(t)
	o.acted = make(chan string, 4)
	c := h.Chat("s1")
	written := time.Now().Add(-5*time.Minute + 30*time.Millisecond)
	c.FoldReply(Fold{Usage: provider.Usage{Input: tail, CacheWrite: prefix}, Route: o.route, Sent: turnSent(o.route, written)})
	if got := arrives(t, "window expiry edge action", o.acted); got != "s1 "+Offload {
		t.Fatalf("at window expiry, Owner.Act received %q, want %q", got, "s1 "+Offload)
	}
	second := time.Now().Add(-250*time.Second + 30*time.Millisecond)
	endedBudget(t, h, o, "s2", second)
	if got := arrives(t, "ended budget edge action", o.acted); got != "s2 "+Compact {
		t.Fatalf("at budget end, Owner.Act received %q, want %q", got, "s2 "+Compact)
	}
	// Verify an offered edge timestamp is not re-queued in the same turn.
	edgeOf := func(c *Chat) *ticket {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.edge
	}
	s2 := h.Chat("s2")
	eventually(t, "edge rescheduling after offers", func() bool {
		next := edgeOf(s2)
		return edgeOf(c) == nil && next != nil && next.when.Equal(second.Add(5*time.Minute))
	})
	if len(o.acted) != 0 {
		t.Fatalf("edge triggered twice: %q", <-o.acted)
	}
}

// Verify adaptive tier upgrades from 5m to 1h after the first pause past 5m and persists across Drop and Carry.
func TestTheAdaptiveTierMovesTo1hAtTheFirstPausePast5m(t *testing.T) {
	h, o := warming(t)
	c := h.Chat("s1")
	c.StartTier(true, "1h")
	if c.Tier() != "5m" || !c.Pending() {
		t.Fatalf("initial adaptive tier=%q pending=%v, want 5m/true", c.Tier(), c.Pending())
	}
	if got := c.Upgrade(time.Now(), Pace{}); got != "5m" {
		t.Fatalf("unused cache upgraded to %q, want 5m", got)
	}
	now := time.Now()
	write := provider.Usage{Input: tail, CacheWrite: prefix}
	c.FoldReply(Fold{Usage: write, Route: o.route, Sent: turnSent(o.route, now.Add(-200*time.Second))})
	if got := c.Upgrade(now, Pace{}); got != "5m" {
		t.Fatalf("warm 5m entry upgraded to %q, want 5m", got)
	}
	c.FoldReply(Fold{Usage: write, Route: o.route, Sent: turnSent(o.route, now.Add(-310*time.Second))})
	c.mu.Lock()
	c.inFlight = now.Add(-100 * time.Second)
	c.mu.Unlock()
	if got := c.Upgrade(now, Pace{}); got != "5m" {
		t.Fatalf("in-flight covered pause upgraded to %q, want 5m", got)
	}
	c.mu.Lock()
	c.inFlight = time.Time{}
	c.mu.Unlock()
	if got := c.Upgrade(now, Pace{Finite: true}); got != "5m" {
		t.Fatalf("finite run upgraded to %q, want 5m", got)
	}
	if got := c.Upgrade(now, Pace{}); got != "1h" || c.Pending() {
		t.Fatalf("after pause past 5m: tier=%q pending=%v, want 1h/false", got, c.Pending())
	}
	c.StartTier(true, "1h")
	if c.Tier() != "1h" {
		t.Fatalf("StartTier reverted upgraded chat to %q, want 1h", c.Tier())
	}
	// Upgraded tier state persists across Drop and Carry.
	h.Drop("s1")
	again := h.Chat("s1")
	again.StartTier(true, "1h")
	if got := again.Upgrade(time.Now(), Pace{}); got != "1h" {
		t.Fatalf("recreated chat tier = %q, want 1h", got)
	}
	h.Carry("s1", "s1-next")
	moved := h.Chat("s1-next")
	moved.StartTier(true, "1h")
	if got := moved.Upgrade(time.Now(), Pace{}); got != "1h" {
		t.Fatalf("carried session tier = %q, want 1h", got)
	}
	// Reset reverts adaptive tier back to 5m.
	moved.Reset()
	if moved.Tier() != "5m" || !moved.Pending() {
		t.Fatalf("reset chat tier = %q, want 5m", moved.Tier())
	}
	// Non-adaptive 1h and automatic 5m tiers do not change.
	pinned := h.Chat("pinned")
	pinned.StartTier(false, "1h")
	if pinned.Tier() != "1h" || pinned.Pending() {
		t.Fatalf("pinned tier=%q pending=%v, want 1h/false", pinned.Tier(), pinned.Pending())
	}
	short := h.Chat("short")
	short.StartTier(true, "5m")
	short.FoldReply(Fold{Usage: write, Route: o.route, Sent: turnSent(o.route, now.Add(-time.Hour))})
	if got := short.Upgrade(now, Pace{}); got != "5m" {
		t.Fatalf("automatic 5m tier = %q, want 5m", got)
	}
}

// Verify adaptive tier upgrades immediately when the clock shows a prior 1h request or an edge compaction.
func TestTheTierFollowsTheStoredClockAndAnEdgeCompaction(t *testing.T) {
	h, o := warming(t)
	c := h.Chat("s1")
	c.StartTier(true, "1h")
	sent := turnSent(o.route, time.Now())
	sent.Attempt.Marker = "1h"
	c.FoldReply(Fold{Usage: provider.Usage{Input: tail, CacheWrite: prefix}, Route: o.route, Sent: sent})
	if got := c.Upgrade(time.Now(), Pace{}); got != "1h" {
		t.Fatalf("tier after 1h clock event = %q, want 1h", got)
	}
	moment := endedBudget(t, h, o, "s2", time.Now())
	edge := h.Chat("s2")
	edge.StartTier(true, "1h")
	if got := edge.Claim(false, moment, large, Pace{}); got != Compact {
		t.Fatalf("Claim = %q, want %q", got, Compact)
	}
	o.mu.Lock()
	o.generation++
	o.mu.Unlock()
	if got := edge.Upgrade(time.Now(), Pace{}); got != "1h" {
		t.Fatalf("tier after edge compaction = %q, want 1h", got)
	}
}

// Verify inFlightWindow resolves marked tiers under ceiling and requires proven/declared windows for automatic routes.
func TestTheInFlightWindowStartsAtTheSend(t *testing.T) {
	t.Parallel()
	sent := time.Unix(1_700_000_000, 0)
	now := sent.Add(time.Second)
	marked := &provider.Sent{At: sent, Attempt: provider.Attempt{Marked: true, Marker: "1h"}}
	if got, ok := inFlightWindow(nil, marked, "", now); !ok || got.tier != "1h" || got.life != time.Hour || !got.until.Equal(sent.Add(time.Hour)) {
		t.Fatalf("marked request inFlightWindow = (%+v, %v)", got, ok)
	}
	if got, ok := inFlightWindow(nil, marked, "5m", now); !ok || got.tier != "5m" || !got.until.Equal(sent.Add(5*time.Minute)) {
		t.Fatalf("marked request under 5m ceiling = (%+v, %v)", got, ok)
	}
	unsent := &provider.Sent{Attempt: provider.Attempt{Marked: true, Marker: "5m"}}
	if got, ok := inFlightWindow(nil, unsent, "", now); !ok || !got.until.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("unsent request inFlightWindow = (%+v, %v)", got, ok)
	}
	automatic := &provider.Sent{At: sent}
	if _, ok := inFlightWindow(nil, automatic, "", now); ok {
		t.Fatal("expected false for unconfirmed automatic route")
	}
	proven := &Window{Confidence: Proven, Tier: "12h"}
	if got, ok := inFlightWindow(proven, automatic, "", now); !ok || got.tier != "30m" {
		t.Fatalf("proven automatic route inFlightWindow = (%+v, %v)", got, ok)
	}
	if _, ok := inFlightWindow(&Window{Confidence: Assumed, Tier: "5m"}, automatic, "", now); ok {
		t.Fatal("expected false for assumed window on automatic route")
	}
}

// Verify Split partitions tokens at the last cache marker and unwraps native Gemini envelopes.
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
		t.Fatalf("automatic cache split = (%d, %d), want (>0, 0)", whole, none)
	}
	cached, uncached := Split(&provider.Sent{Body: body(0)}, provider.ImageTokens)
	if cached <= 0 || uncached <= 0 || cached >= whole || uncached >= whole {
		t.Fatalf("marker on first message split = (%d, %d) of %d", cached, uncached, whole)
	}
	if last, rest := Split(&provider.Sent{Body: body(2)}, provider.ImageTokens); rest != 0 || last <= cached {
		t.Fatalf("marker on last message split = (%d, %d), want (>%d, 0)", last, rest, cached)
	}
	head := []byte(`{"system":[{"type":"text","text":"` + words + `","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"` +
		words + `"}]}`)
	if held, billed := Split(&provider.Sent{Body: head}, provider.ImageTokens); held <= 0 || billed <= 0 {
		t.Fatalf("system marker split = (%d, %d), want (>0, >0)", held, billed)
	}
	wrapped := []byte(`{"project":"p","request":` + string(body(-1)) + `}`)
	if inner, _ := Split(&provider.Sent{Body: wrapped, Mode: provider.ModeGeminiNative}, provider.ImageTokens); inner != whole {
		t.Fatalf("native envelope cached=%d, want %d", inner, whole)
	}
}

// Verify route learning requires two sessions to infer no-cache, write-on-hit, and shortened lifetimes.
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
		t.Fatalf("first write should not set rule, got %q", rule(true))
	}
	for range 2 {
		observe(Observation{Explicit: true, Write: prefix, Known: true, Gap: time.Minute, Tier: 5 * time.Minute, Session: "a"})
	}
	if rule(true) != "" {
		t.Fatalf("single-session misses should not set rule, got %q", rule(true))
	}
	observe(Observation{Explicit: true, Write: prefix, Known: true, Gap: time.Minute, Tier: 5 * time.Minute, Session: "b"})
	if rule(true) != RuleNoCache || routes.WarmingRule(route, true, 5*time.Minute, now) != RuleNoCache {
		t.Fatalf("two-session misses rule = %q, want %q", rule(true), RuleNoCache)
	}
	// Unmarked requests inherit no-cache until an automatic cache read is observed.
	if got := routes.WarmingRule(route, false, 30*time.Minute, now); got != RuleNoCache {
		t.Fatalf("unmarked WarmingRule = %q, want %q", got, RuleNoCache)
	}
	observe(Observation{Read: prefix, Session: "a"})
	if got := routes.WarmingRule(route, false, 30*time.Minute, now); got != "" {
		t.Fatalf("WarmingRule after automatic read = %q, want empty", got)
	}

	// Verify write-on-hit detection across two sessions.
	rewrite := acmeRoute("acme/rewrite-1")
	for _, session := range []string{"a", "b"} {
		routes.Observe(Observation{Route: rewrite, Explicit: true, Read: prefix, Write: prefix, Replay: true, Known: true, Gap: time.Minute,
			Tier: 5 * time.Minute, Session: session, Now: now})
	}
	if got := routes.Rule(rewrite, true, 5*time.Minute, now); got != RuleWriteOnHit {
		t.Fatalf("write-on-hit rule = %q, want %q", got, RuleWriteOnHit)
	}

	// Verify learned lifetime detection from two sessions under a 5m tier.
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
		t.Fatalf("learned lifetime rule = %q", got)
	}
	if learned, rule, ok := h.learned(short, true, span{until: now.Add(5 * time.Minute), life: 5 * time.Minute, tier: "5m"}, now); !ok ||
		learned.life != 200*time.Second || !learned.until.Equal(now.Add(200*time.Second)) || rule != got {
		t.Fatalf("learned span = (%+v, %q, %v)", learned, rule, ok)
	}
	if _, rule, ok := h.learned(route, true, span{until: now.Add(5 * time.Minute), life: 5 * time.Minute, tier: "5m"}, now); ok ||
		rule != RuleNoCache {
		t.Fatalf("expected no-cache route not to warm, got (%q, %v)", rule, ok)
	}
	tiny := acmeRoute("acme/tiny-1")
	for _, o := range []Observation{{Read: prefix, Gap: 10 * time.Second, Session: "a"}, {Write: prefix, Gap: 50 * time.Second, Session: "a"},
		{Write: prefix, Gap: 60 * time.Second, Session: "b"}} {
		o.Route, o.Explicit, o.Known, o.Tier, o.Now = tiny, true, true, 5*time.Minute, now
		routes.Observe(o)
	}
	if got := routes.Rule(tiny, true, 5*time.Minute, now); got != RuleShortLived {
		t.Fatalf("sub-minute lifetime rule = %q, want %q", got, RuleShortLived)
	}
	for _, text := range []string{RuleNoCache, "lifetime:", "lifetime:-5", "lifetime:abc", "lifetime:+Inf"} {
		if _, ok := RuleLife(text); ok {
			t.Errorf("expected RuleLife(%q) to return false", text)
		}
	}
	// Verify routine hits do not increment stored sample counts.
	for _, session := range []string{"a", "b"} {
		at(Observation{Read: prefix, Gap: 100 * time.Second, Session: session})
	}
	before := routes.store()[KeyOf(short, true)].Samples
	at(Observation{Read: prefix, Gap: 90 * time.Second, Session: "a"})
	if after := routes.store()[KeyOf(short, true)].Samples; after != before {
		t.Fatalf("routine hit changed samples from %d to %d", before, after)
	}
}

// Verify Line, UsageLine, TimeLeft, and Duration formatting across all window states.
func TestTheContextLineNamesTheWindowsState(t *testing.T) {
	t.Parallel()
	refreshed := time.Unix(1_700_000_000, 0)
	w := &Window{Guaranteed: refreshed.Add(time.Hour), Estimated: refreshed.Add(time.Hour), Refreshed: refreshed, Tier: "1h", Confidence: Proven}
	for _, c := range []struct {
		now  time.Time
		want string
	}{
		{refreshed.Add(48 * time.Second), "Prompt cache: warm until " + w.Guaranteed.Local().Format("15:04") + " (59m 12s left; 1h, proven)."},
		{refreshed.Add(75 * time.Minute), "Prompt cache: expired 15m ago (1h, proven), so the next message processes the entire prompt again."},
	} {
		if got := Line(w, LineExtras{}, c.now); got != c.want {
			t.Errorf("at %s: Line = %q, want %q", c.now.Sub(refreshed), got, c.want)
		}
	}
	mixed := &Window{Guaranteed: refreshed.Add(5 * time.Minute), Estimated: refreshed.Add(time.Hour), Tier: "5m", Confidence: Proven}
	if got := Line(mixed, LineExtras{}, refreshed.Add(10*time.Minute)); !strings.HasPrefix(got, "Prompt cache: may still be warm until ") ||
		!strings.Contains(got, "at most 50m more") {
		t.Fatalf("uncertain window Line = %q", got)
	}
	for reason, wantSubstr := range map[string]string{reasonCompacted: "changed since", reasonRouteChanged: "changed since", reasonRotated: "changed since",
		ReasonRuntime: "sets its own cache options", reasonStorage: "could not be read", "": "does not publish"} {
		if got := Line(&Window{Confidence: Unsure, Reason: reason}, LineExtras{}, refreshed); !strings.Contains(got, "unknown (") ||
			!strings.Contains(got, wantSubstr) {
			t.Errorf("reason=%q: Line = %q, want %q", reason, got, wantSubstr)
		}
	}
	if Line(nil, LineExtras{Pending: true}, refreshed) != "" {
		t.Fatal("expected empty Line for nil window")
	}
	if got := Line(w, LineExtras{Pending: true, Learned: RuleShortLived, WarmingOff: true}, refreshed); !strings.Contains(got, "then 1h") ||
		!strings.Contains(got, "Learned: short-lived.") || !strings.Contains(got, "Keep-alives: off") {
		t.Fatalf("Line with extras = %q", got)
	}
	if got := UsageLine(refreshed.Add(90*time.Second), Live, refreshed); !strings.Contains(got, "live, 1m 30s left") {
		t.Fatalf("live UsageLine = %q", got)
	}
	for _, c := range []struct {
		until time.Time
		state State
	}{{refreshed, Live}, {time.Time{}, Gone}} {
		if got := UsageLine(c.until, c.state, refreshed); !strings.HasPrefix(got, "Prompt cache: cold") {
			t.Errorf("expired/cold UsageLine = %q", got)
		}
	}
	if UsageLine(time.Time{}, Unknown, refreshed) != "" {
		t.Fatal("expected empty UsageLine for Unknown state")
	}
	for d, want := range map[time.Duration]string{59 * time.Second: "<1m", 2*time.Minute + 59*time.Second: "2m", time.Hour: "1h",
		time.Hour + 5*time.Minute: "1h 5m"} {
		if got := TimeLeft(refreshed.Add(d), refreshed); got != want {
			t.Errorf("TimeLeft(%s) = %q, want %q", d, got, want)
		}
	}
	for d, want := range map[time.Duration]string{-time.Second: "0s", 59 * time.Second: "59s", 2 * time.Minute: "2m", 61 * time.Minute: "1h 1m",
		2 * time.Hour: "2h"} {
		if got := Duration(d); got != want {
			t.Errorf("Duration(%s) = %q, want %q", d, got, want)
		}
	}
}
