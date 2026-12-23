package promptcache

import (
	"math"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// origin is the reference timestamp used by clock unit tests.
var origin = time.Unix(1_700_000_000, 0)

func at(seconds float64) time.Time {
	return origin.Add(time.Duration(seconds * float64(time.Second)))
}

// routeAt returns a synthetic acme provider route for address.
func routeAt(address string) provider.Route {
	return provider.Route{Provider: "acme", Model: "acme/fast-1", BaseURL: address}
}

var acme = routeAt("https://api.acme.test/v1")

// liveOn returns a Witness for session s1 at generation 0 on route.
func liveOn(route provider.Route) Witness {
	return Witness{Session: "s1", Route: RouteOf(route)}
}

// markedAt returns a sent marked request at seconds offset for tier.
func markedAt(seconds float64, tier string) *provider.Sent {
	return &provider.Sent{At: at(seconds), Attempt: provider.Attempt{Marked: true, Marker: tier}}
}

// automaticAt returns a sent unmarked request at seconds offset for tier.
func automaticAt(seconds float64, tier string) *provider.Sent {
	return &provider.Sent{At: at(seconds), Attempt: provider.Attempt{Tier: tier}}
}

// windowEnds returns the tier, confidence, and guaranteed/estimated offsets in seconds from origin (-1 if zero).
func windowEnds(t *testing.T, w *Window) (string, Confidence, float64, float64) {
	t.Helper()
	if w == nil {
		t.Fatal("no window")
	}
	seconds := func(moment time.Time) float64 {
		if moment.IsZero() {
			return -1
		}
		return moment.Sub(origin).Seconds()
	}
	return w.Tier, w.Confidence, seconds(w.Guaranteed), seconds(w.Estimated)
}

func expectEnds(t *testing.T, w *Window, tier string, confidence Confidence, guaranteed, estimated float64) {
	t.Helper()
	gotTier, gotConfidence, gotGuaranteed, gotEstimated := windowEnds(t, w)
	if gotTier != tier || gotConfidence != confidence || gotGuaranteed != guaranteed || gotEstimated != estimated {
		t.Fatalf("window = %s %s guaranteed=%v estimated=%v, want %s %s guaranteed=%v estimated=%v", gotTier, gotConfidence,
			gotGuaranteed, gotEstimated, tier, confidence, guaranteed, estimated)
	}
}

// Verify marked write splits prove the tier, reads refresh it, and server downgrades (5m vs requested 1h) are respected.
func TestASplitProvesTheTierAndAReadRestartsIt(t *testing.T) {
	t.Parallel()
	var k clock
	live := liveOn(acme)
	write := provider.Usage{Input: 5, Output: 1, CacheWrite: 4096, Writes: provider.Writes{0, 0, 4096, 0}}
	k.fold(Fold{Usage: write, Route: acme, Sent: markedAt(1_000, "1h")}, live, nil, at(1_000))
	expectEnds(t, k.window(live), "1h", Proven, 4_600, 4_600)

	read := provider.Usage{Input: 5, Output: 1, CacheRead: 4096}
	k.fold(Fold{Usage: read, Route: acme, Sent: markedAt(2_000, "1h")}, live, nil, at(2_000))
	expectEnds(t, k.window(live), "1h", Proven, 5_600, 5_600)

	downgraded := provider.Usage{Input: 5, Output: 1, CacheWrite: 4096, Writes: provider.Writes{4096, 0, 0, 0}}
	k.fold(Fold{Usage: downgraded, Route: acme, Sent: markedAt(3_000, "1h")}, live, nil, at(3_000))
	expectEnds(t, k.window(live), "5m", Proven, 3_300, 3_300)
}

// Verify mixed-tier writes guarantee the shorter tier and estimate expiry at the longer tier.
func TestMixedTiersInOneReplyGuaranteeOnlyTheShorter(t *testing.T) {
	t.Parallel()
	var k clock
	live := liveOn(acme)
	mixed := provider.Usage{Input: 5, Output: 1, CacheWrite: 6000, Writes: provider.Writes{2000, 0, 4000, 0}}
	k.fold(Fold{Usage: mixed, Route: acme, Sent: markedAt(1_000, "1h")}, live, nil, at(1_000))
	w := k.window(live)
	if len(w.Coverage) != 2 || !w.Coverage["5m"].Equal(at(1_300)) || !w.Coverage["1h"].Equal(at(4_600)) {
		t.Fatalf("unexpected coverage: %v", w.Coverage)
	}
	expectEnds(t, w, "5m", Proven, 1_300, 4_600)
}

// Verify an automatic 12h write deadline is anchored at write time and extended only if a read adds 30m past it.
func TestAnAutomatic12hDeadlineIsFixedAtTheWrite(t *testing.T) {
	t.Parallel()
	var k clock
	live := liveOn(acme)
	write := provider.Usage{Input: 360, Output: 2, CacheWrite: 3640, Writes: provider.Writes{0, 0, 0, 3640}}
	k.fold(Fold{Usage: write, Route: acme, Sent: automaticAt(1_000, "12h")}, live, nil, at(1_000))
	expectEnds(t, k.window(live), "12h", Proven, 44_200, 44_200)
	read := provider.Usage{Input: 360, Output: 2, CacheRead: 3640}
	k.fold(Fold{Usage: read, Route: acme, Sent: automaticAt(2_000, "12h")}, live, nil, at(2_000))
	expectEnds(t, k.window(live), "12h", Proven, 44_200, 44_200)
	k.fold(Fold{Usage: read, Route: acme, Sent: automaticAt(44_000, "12h")}, live, nil, at(44_000))
	if _, _, guaranteed, _ := windowEnds(t, k.window(live)); guaranteed != 45_800 {
		t.Fatalf("expected guaranteed 45_800 near 12h deadline, got %v", guaranteed)
	}
}

// Verify unmarked routes default to a declared 30m automatic cache renewed by reads.
func TestAnAutomaticCacheHoldsHalfAnHourRenewedByARead(t *testing.T) {
	t.Parallel()
	var k clock
	live := liveOn(acme)
	usage := provider.Usage{Input: 1000, Output: 2, CacheRead: 3000}
	k.fold(Fold{Usage: usage, Route: acme, Sent: automaticAt(1_000, "")}, live, nil, at(1_000))
	w := k.window(live)
	expectEnds(t, w, "30m", Declared, 2_800, 2_800)
	if !Cold(w, at(2_800)) || Cold(w, at(2_799)) || !Warm(w, at(2_799)) || Warm(w, at(2_800)) {
		t.Fatal("expected window warm before expiry and cold at expiry")
	}
	k.fold(Fold{Usage: usage, Route: acme, Sent: automaticAt(2_000, "")}, live, nil, at(2_000))
	expectEnds(t, k.window(live), "30m", Declared, 3_800, 3_800)
}

// Verify cache isolation by port/path/scheme, trailing-slash normalization, compaction invalidation, and no-op replies.
func TestTheCacheMovesWithTheRouteAndDiesAtCompaction(t *testing.T) {
	t.Parallel()
	var k clock
	route := routeAt("http://203.0.113.5:8000/v1")
	live := liveOn(route)
	usage := provider.Usage{Input: 200, Output: 3, CacheWrite: 4800}
	k.fold(Fold{Usage: usage, Route: route, Sent: markedAt(1_000, "5m")}, live, nil, at(1_000))
	expectEnds(t, k.window(live), "5m", Declared, 1_300, 1_300)

	compacted := live
	compacted.Generation = 1
	if w := k.window(compacted); w.Confidence != Unsure || w.Reason != reasonCompacted {
		t.Fatalf("after compaction: confidence=%s reason=%q, want %s/%q", w.Confidence, w.Reason, Unsure, reasonCompacted)
	}
	for _, moved := range []string{"http://203.0.113.5:8001/v1", "http://203.0.113.5:8000/other/v1", "https://203.0.113.5:8000/v1"} {
		if w := k.window(liveOn(routeAt(moved))); w.Confidence != Unsure || w.Reason != reasonRouteChanged {
			t.Errorf("at %s: confidence=%s reason=%q, want %s/%q", moved, w.Confidence, w.Reason, Unsure, reasonRouteChanged)
		}
	}
	for _, same := range []string{"http://203.0.113.5:8000/v1/", "HTTP://203.0.113.5:8000/v1", "http://203.0.113.5:8000/v1#frag"} {
		if w := k.window(liveOn(routeAt(same))); w.Confidence != Declared {
			t.Errorf("at %s: confidence=%s reason=%q, want %s", same, w.Confidence, w.Reason, Declared)
		}
	}
	other := live
	other.Session = "s2"
	if w := k.window(other); w.Reason != reasonRotated {
		t.Fatalf("different session: confidence=%s reason=%q, want %q", w.Confidence, w.Reason, reasonRotated)
	}
	if event := k.fold(Fold{Usage: provider.Usage{Input: 10, Output: 1}, Route: route, Sent: markedAt(1_200, "5m")}, live, nil,
		at(1_200)); event != nil {
		t.Fatalf("expected nil event for zero cache usage, got %+v", event)
	}
	expectEnds(t, k.window(live), "5m", Declared, 1_300, 1_300)
}

// Verify route ceiling clamps declared marked tiers and sets the ceiling reason.
func TestARouteCeilingClampsTheDeclaredTier(t *testing.T) {
	t.Parallel()
	live := liveOn(acme)
	cases := []struct {
		asked, ceiling string
		read, write    int64
		tier           string
		guaranteed     float64
		reason         string
	}{
		{"1h", "1h", 0, 4800, "1h", 4_600, "route_ceiling_1h"},
		{"5m", "5m", 4800, 0, "5m", 1_300, "route_ceiling_5m"},
		{"1h", "5m", 0, 4800, "5m", 1_300, "route_ceiling_5m"},
		{"1h", "", 0, 4800, "1h", 4_600, "requested"},
		{"", "", 0, 4800, "5m", 1_300, "requested"},
	}
	for _, c := range cases {
		var k clock
		k.fold(Fold{Usage: provider.Usage{Input: 200, CacheRead: c.read, CacheWrite: c.write}, Route: acme, Sent: markedAt(1_000, c.asked),
			Ceiling: c.ceiling}, live, nil, at(1_000))
		w := k.window(live)
		expectEnds(t, w, c.tier, Declared, c.guaranteed, c.guaranteed)
		if w.Reason != c.reason {
			t.Errorf("asked=%q ceiling=%q: reason=%q, want %q", c.asked, c.ceiling, w.Reason, c.reason)
		}
	}
}

// Verify a delayed keep-alive reply uses its arm-time witness and does not revive a compacted prompt's window.
func TestADelayedReplyKeepsItsArmTimeWitness(t *testing.T) {
	t.Parallel()
	var k clock
	live := liveOn(acme)
	armed := live
	read := provider.Usage{CacheRead: 4096}
	k.fold(Fold{Usage: read, Route: acme, Sent: markedAt(1_000, "1h"), Witness: &armed}, live, nil, at(1_000))
	if w := k.window(live); w.Confidence != Declared {
		t.Fatalf("unchanged prompt keep-alive confidence = %s, want %s", w.Confidence, Declared)
	}
	live.Generation++
	k.fold(Fold{Usage: read, Route: acme, Sent: markedAt(1_100, "1h"), Witness: &armed}, live, nil, at(1_100))
	if w := k.window(live); w.Confidence != Unsure || w.Reason != reasonCompacted {
		t.Fatalf("stale keep-alive: confidence=%s reason=%q, want %s/%q", w.Confidence, w.Reason, Unsure, reasonCompacted)
	}
}

// Verify WarmUntil transitions across nil, live, in-flight extended, cold, and unreadable-storage states.
func TestWarmUntilReadsLiveThenCold(t *testing.T) {
	t.Parallel()
	if _, state := WarmUntil(nil, time.Time{}); state != Unknown {
		t.Fatalf("nil window state = %v, want %v", state, Unknown)
	}
	var k clock
	live := liveOn(acme)
	write := provider.Usage{Input: 5, CacheWrite: 4096, Writes: provider.Writes{4096, 0, 0, 0}}
	k.fold(Fold{Usage: write, Route: acme, Sent: markedAt(1_000, "5m")}, live, nil, at(1_000))
	if end, state := WarmUntil(k.window(live), time.Time{}); state != Live || !end.Equal(at(1_300)) {
		t.Fatalf("5m write state=%v end=%v, want %v/%v", state, end, Live, at(1_300))
	}
	if end, state := WarmUntil(k.window(live), at(1_250)); state != Live || !end.Equal(at(1_550)) {
		t.Fatalf("in-flight extended state=%v end=%v, want %v/%v", state, end, Live, at(1_550))
	}
	compacted, moved, rotated, unread := live, liveOn(routeAt("https://proxy.example/v1")), live, live
	compacted.Generation, rotated.Session, unread.Generation = 1, "s2", StorageUnavailable
	for name, witness := range map[string]Witness{"compacted": compacted, "moved": moved, "rotated": rotated} {
		if end, state := WarmUntil(k.window(witness), time.Time{}); state != Gone || !end.IsZero() {
			t.Errorf("%s: state=%v end=%v, want %v/zero", name, state, end, Gone)
		}
	}
	if _, state := WarmUntil(k.window(unread), time.Time{}); state != Unknown {
		t.Errorf("unreadable generation state = %v, want %v", state, Unknown)
	}
	if _, state := WarmUntil((&clock{}).window(live), time.Time{}); state != Unknown {
		t.Errorf("unrestored clock state = %v, want %v", state, Unknown)
	}
}

// Verify coldAt requires a changed route or an expired proven/declared window with no in-flight keep-alive.
func TestColdAtNeedsAProvenEndAndNoKeepAliveInFlight(t *testing.T) {
	t.Parallel()
	var k clock
	live := liveOn(acme)
	k.fold(Fold{Usage: provider.Usage{Input: 5, CacheWrite: 4096}, Route: acme, Sent: markedAt(1_000, "5m")}, live, nil, at(1_000))
	w := k.window(live)
	if coldAt(w, time.Time{}, at(1_299)) || !coldAt(w, time.Time{}, at(1_300)) || coldAt(w, at(1_290), at(1_400)) {
		t.Fatal("unexpected coldAt result for live, expired, or in-flight window")
	}
	if !coldAt(k.window(liveOn(routeAt("https://proxy.example/v1"))), at(1_290), at(1_000)) {
		t.Fatal("expected coldAt=true after route change")
	}
	assumed := &Window{Confidence: Assumed, Estimated: at(1_300)}
	if coldAt(assumed, time.Time{}, at(9_000)) || coldAt(nil, time.Time{}, at(9_000)) {
		t.Fatal("expected coldAt=false for assumed or nil window")
	}
}

// Verify Event JSON round-tripping, invalid JSON rejection, and StoredWindow validation against session, generation, and route.
func TestAStoredClockReadsBackAndIsChecked(t *testing.T) {
	t.Parallel()
	var k clock
	live := liveOn(acme)
	event := k.fold(Fold{Usage: provider.Usage{Input: 5, CacheWrite: 6000, Writes: provider.Writes{2000, 0, 4000, 0}}, Route: acme,
		Sent: markedAt(1_000, "1h"), Upstream: "up-1", Ceiling: "1h"}, live, nil, at(1_000))
	back, ok := ParseEvent(event.JSON())
	if !ok || back.Route != event.Route || back.Tier != event.Tier || back.Confidence != event.Confidence || !back.Guaranteed.Equal(event.Guaranteed) ||
		!back.Estimated.Equal(event.Estimated) || len(back.Coverage) != 2 || back.Upstream != "up-1" || back.Ceiling != "1h" || back.Session != "s1" {
		t.Fatalf("round-tripped event = %+v, want %+v", back, event)
	}
	for _, text := range []string{"", "{}", "null", "[]", `{"route":["a","b","c"]}`, "not json", event.JSON()[:20]} {
		if _, ok := ParseEvent(text); ok {
			t.Errorf("expected ParseEvent(%q) to fail", text)
		}
	}
	if w := StoredWindow(event.JSON(), "s1", 0, acme); w.Confidence != Proven {
		t.Fatalf("stored window: confidence=%s reason=%q, want %s", w.Confidence, w.Reason, Proven)
	}
	for name, c := range map[string]struct {
		session    string
		generation int64
		route      provider.Route
		reason     string
	}{
		"another session":     {"s2", 0, acme, reasonRotated},
		"a later generation":  {"s1", 1, acme, reasonCompacted},
		"an unread store":     {"s1", StorageUnavailable, acme, reasonStorage},
		"another saved model": {"s1", 0, provider.Route{Provider: "acme", Model: "acme/slow-2"}, reasonRouteChanged},
	} {
		if w := StoredWindow(event.JSON(), c.session, c.generation, c.route); w.Confidence != Unsure || w.Reason != c.reason {
			t.Errorf("%s: confidence=%s reason=%q, want %s/%q", name, w.Confidence, w.Reason, Unsure, c.reason)
		}
	}
	// Partial saved routes only check populated fields.
	if w := StoredWindow(event.JSON(), "s1", 0, provider.Route{Model: "acme/fast-1"}); w.Confidence != Proven {
		t.Fatalf("partial saved route: confidence=%s reason=%q, want %s", w.Confidence, w.Reason, Proven)
	}
}

// Verify clock restore falls back to an assumed window when no event is stored, and ignores nil storage.
func TestARestoredClockWithoutAnEventIsAssumed(t *testing.T) {
	t.Parallel()
	live := liveOn(acme)
	var none clock
	none.restore(nil, Fallback{}, "s1")
	if w := none.window(live); w != nil {
		t.Fatalf("expected nil window for unused cache, got %+v", w)
	}
	var assumed clock
	assumed.restore(&sessions.CacheClock{LastAssistant: at(1_000)}, Fallback{Route: RouteOf(acme), Marked: true, Tier: "1h"}, "s1")
	w := assumed.window(live)
	expectEnds(t, w, "1h", Assumed, -1, 4_600)
	if Warm(w, at(1_001)) || coldAt(w, time.Time{}, at(9_000)) {
		t.Fatal("assumed window must not report Warm or coldAt")
	}
	var automatic clock
	automatic.restore(&sessions.CacheClock{LastAssistant: at(1_000)}, Fallback{Route: RouteOf(acme)}, "s1")
	expectEnds(t, automatic.window(live), "30m", Assumed, -1, 2_800)
	// Stored events take precedence over fallback, and restore runs only once.
	var stored clock
	text := (&Event{Route: RouteOf(acme), Destination: RouteOf(acme), Class: classMarked, Sent: at(1_000), Write: 10, Tier: "5m",
		Confidence: Declared, Coverage: map[string]time.Time{"5m": at(1_300)}, Guaranteed: at(1_300), Estimated: at(1_300)}).JSON()
	stored.restore(&sessions.CacheClock{Text: text, LastAssistant: at(5_000)}, Fallback{Route: RouteOf(acme), Marked: true, Tier: "1h"}, "s1")
	expectEnds(t, stored.window(live), "5m", Declared, 1_300, 1_300)
	stored.restore(&sessions.CacheClock{LastAssistant: at(9_000)}, Fallback{Route: RouteOf(acme), Marked: true, Tier: "1h"}, "s1")
	expectEnds(t, stored.window(live), "5m", Declared, 1_300, 1_300)
}

// Verify local routes use server eviction timeout for expiry and report Unknown when eviction never occurs.
func TestALocalRouteEndsWhenItsServerUnloads(t *testing.T) {
	t.Parallel()
	live := liveOn(acme)
	var k clock
	k.fold(Fold{Usage: provider.Usage{CacheWrite: 4096}, Route: acme, Sent: automaticAt(1_000, ""), Local: true, Evicts: 10 * time.Minute}, live,
		nil, at(1_020))
	expectEnds(t, k.window(live), "30m", Declared, 1_620, 1_620)
	var never clock
	never.fold(Fold{Usage: provider.Usage{CacheWrite: 4096}, Route: acme, Sent: automaticAt(1_000, ""), Local: true}, live, nil, at(1_020))
	if _, state := WarmUntil(never.window(live), time.Time{}); state != Unknown {
		t.Fatalf("local route with zero eviction state = %v, want %v", state, Unknown)
	}
}

// Verify RequestTier resolves marked tiers under route ceiling and defaults automatic writes to 30m.
func TestRequestTierIsWhatTheMarkersDeclare(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		sent    *provider.Sent
		ceiling string
		writes  int64
		want    string
	}{
		{markedAt(0, "1h"), "", 1, "1h"},
		{markedAt(0, "1h"), "5m", 1, "5m"},
		{markedAt(0, ""), "", 1, "5m"},
		{markedAt(0, "1h"), "", 0, ""},
		{automaticAt(0, "12h"), "", 1, "30m"},
		{nil, "", 1, ""},
	} {
		if got := RequestTier(c.sent, c.ceiling, c.writes); got != c.want {
			t.Errorf("RequestTier(%+v, %q, %d) = %q, want %q", c.sent, c.ceiling, c.writes, got, c.want)
		}
	}
}

// Verify keep-alive cost evaluation against prevented cache write cost (USD per million tokens).
func TestAKeepAlivePaysOnlyBelowTheRewriteItPrevents(t *testing.T) {
	t.Parallel()
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-12 }
	big := provider.Price{Input: "5", Output: "25", CacheRead: "0.5", CacheWrite: "6.25"}
	d := Evaluate(big, 100_000, 0, 0, 0, 1)
	if math.Round(d.Warm*1e4)/1e4 != 0.05 || math.Round(d.Miss*1e4)/1e4 != 0.575 || d.Action != warmAction || !d.Available || !d.Within {
		t.Fatalf("unexpected decision for 100k cached tokens: %+v", d)
	}
	// Uncached tail tokens are billed at the input rate.
	d = Evaluate(big, 10_000, 110_000, 0, 0, 1)
	if !near(d.Warm, 10_000*0.5e-6+110_000*5e-6+25e-6) || d.Action != stopAction {
		t.Fatalf("unexpected decision for small prefix with large tail: %+v", d)
	}
	// No minimum dollar threshold, but prefixes below MinCacheable are ineligible.
	cheap := provider.Price{Input: "0.09", Output: "0.18", CacheRead: "0.018", CacheWrite: "0.09"}
	if d := Evaluate(cheap, 20_000, 0, 0, 0, 1); d.Action != warmAction {
		t.Fatalf("unexpected decision for cheap route: %+v", d)
	}
	if d := Evaluate(cheap, 900, 0, 0, 0, 1); d.Action != stopAction || d.Available || d.Reason() != "cache economics unavailable" {
		t.Fatalf("unexpected decision below MinCacheable: %+v", d)
	}
	// Per-request fees are included in refresh cost.
	if d := Evaluate(provider.Price{Input: "5", Output: "25", CacheRead: "0.5", CacheWrite: "6.25", Request: "0"}, 120_000, 3, 0, 0, 1); d.Action != warmAction {
		t.Fatalf("unexpected decision with zero request fee: %+v", d)
	}
	if d := Evaluate(provider.Price{Input: "5", Output: "25", CacheRead: "0.5", CacheWrite: "6.25", Request: "5"}, 120_000, 3, 0, 0, 1); d.Action != stopAction {
		t.Fatalf("unexpected decision with $5 request fee: %+v", d)
	}
	// Cumulative spend plus next refresh must not exceed prevented write savings.
	d = Evaluate(big, 120_000, 0, 0, 0, 1)
	affordable := math.Floor(d.Miss / d.Warm)
	if within := Evaluate(big, 120_000, 0, (affordable-1)*d.Warm, 0, 1); within.Action != warmAction {
		t.Fatalf("expected warm within budget, got %+v", within)
	}
	if over := Evaluate(big, 120_000, 0, affordable*d.Warm, 0, 1); over.Action != stopAction || over.Within ||
		over.Reason() != "refreshes would cost more than the cache write they prevent" {
		t.Fatalf("expected stop over budget, got %+v", over)
	}
	// Observed cost of the previous refresh floors the next reservation.
	if d := Evaluate(big, 100_000, 0, 0, 0.3, 1); !near(d.Warm, 0.3) {
		t.Fatalf("Warm = %v, want 0.3", d.Warm)
	}
	// Missing write rates fall back to input rate; invalid rates evaluate to zero.
	if d := Evaluate(provider.Price{Input: "5", CacheRead: "0.5"}, 100_000, 0, 0, 0, 0); !near(d.Miss, 0.45) || d.Action != warmAction {
		t.Fatalf("unexpected decision without write rate: %+v", d)
	}
	for _, rate := range []string{"", "NaN", "Inf", "-Inf", "free"} {
		if d := Evaluate(provider.Price{Input: rate, CacheRead: rate, CacheWrite: rate}, 100_000, 0, 0, 0, 1); d.Available || d.Action != stopAction {
			t.Errorf("rate=%q: expected unavailable stop, got %+v", rate, d)
		}
	}
	// Prompts exceeding the token threshold use the Above rate tier.
	tiered := provider.Price{Input: "5", CacheRead: "0.5", CacheWrite: "6.25", Threshold: 200_000,
		Above: &provider.Price{Input: "10", CacheRead: "1", CacheWrite: "12.5"}}
	if d := Evaluate(tiered, 150_000, 60_000, 0, 0, 0); !near(d.Warm, 150_000*1e-6+60_000*10e-6) || !near(d.Miss, 150_000*12.5e-6-150_000*1e-6) {
		t.Fatalf("unexpected decision above threshold: %+v", d)
	}
	if d := Evaluate(tiered, 150_000, 50_000, 0, 0, 0); !near(d.Warm, 150_000*0.5e-6+50_000*5e-6) {
		t.Fatalf("unexpected decision at threshold: %+v", d)
	}
}

// Verify long-TTL writes use CacheWriteLong or fall back to 2x Input, including Above tiers.
func TestLongWritesTakeTheLongRate(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		price provider.Price
		want  string
	}{
		{provider.Price{Input: "3", CacheWrite: "3.75", CacheWriteLong: "6"}, "6"},
		{provider.Price{Input: "3", CacheWrite: "3.75"}, "6"},
		{provider.Price{CacheWrite: "3.75"}, "3.75"},
		{provider.Price{Input: " ", CacheWrite: "3.75"}, "3.75"},
	} {
		if got := longWrites(c.price).CacheWrite; got != c.want {
			t.Errorf("longWrites(%+v).CacheWrite = %q, want %q", c.price, got, c.want)
		}
	}
	above := longWrites(provider.Price{Input: "3", Threshold: 200_000, Above: &provider.Price{Input: "6"}})
	if above.Above == nil || above.Above.CacheWrite != "12" {
		t.Fatalf("Above.CacheWrite = %+v, want 12", above.Above)
	}
}

// Verify Delay schedules refreshes at 5/6 of TTL with at least a 10s margin.
func TestAKeepAliveGoesAtFiveSixthsOfTheLife(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		life, delay time.Duration
		ok          bool
	}{
		{5 * time.Minute, 250 * time.Second, true},
		{time.Hour, 50 * time.Minute, true},
		{30 * time.Second, 20 * time.Second, true},
		{12 * time.Second, 2 * time.Second, true},
		{11 * time.Second, time.Second, true},
		{10 * time.Second, 0, false},
		{0, 0, false},
	} {
		if delay, ok := Delay(c.life); delay != c.delay || ok != c.ok {
			t.Errorf("Delay(%s) = (%s, %v), want (%s, %v)", c.life, delay, ok, c.delay, c.ok)
		}
	}
}

// Verify Diverged identifies the first modified prompt piece while ignoring key order and cache marker moves.
func TestDivergenceNamesTheFirstPieceThatChanged(t *testing.T) {
	t.Parallel()
	base := `{"model":"acme/fast-1","system":"be brief","tools":[{"name":"t"}],"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"yo"}]}`
	previous := Pieces([]byte(base))
	for _, c := range []struct{ body, want string }{
		{base, "none"},
		{`{"messages":[{"content":"hi","role":"user"},{"role":"assistant","content":"yo"}],"tools":[{"name":"t"}],"system":"be brief","model":"acme/fast-1"}`, "none"},
		{`{"model":"acme/fast-1","system":"be brief","tools":[{"name":"t"}],"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]},{"role":"assistant","content":"yo"},{"role":"user","content":"more"}]}`, "none"},
		{`{"model":"acme/slow-2","system":"be brief","tools":[{"name":"t"}],"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"yo"}]}`, "model"},
		{`{"model":"acme/fast-1","system":"be long","tools":[{"name":"t"}],"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"yo"}]}`, "system"},
		{`{"model":"acme/fast-1","system":"be brief","tools":[{"name":"u"}],"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"yo"}]}`, "tools"},
		{`{"model":"acme/fast-1","system":"be brief","tools":[{"name":"t"}],"messages":[{"role":"user","content":"hey"},{"role":"assistant","content":"yo"}]}`, "user"},
		{`{"model":"acme/fast-1","system":"be brief","tools":[{"name":"t"}],"messages":[{"role":"user","content":"hi"}]}`, "truncated"},
	} {
		if got := Diverged(previous, Pieces([]byte(c.body))); got != c.want {
			t.Errorf("Diverged(%s) = %q, want %q", c.body, got, c.want)
		}
	}
	if Diverged(nil, previous) != "unknown" || Pieces([]byte("[1]")) != nil || Pieces([]byte("nope")) != nil {
		t.Fatal("expected unknown for nil baseline and nil Pieces for non-object JSON")
	}
}
