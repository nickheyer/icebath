package promptcache

import (
	"math"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// A moment the tests count seconds from, as upstream's tests count from epoch seconds
var origin = time.Unix(1_700_000_000, 0)

func at(seconds float64) time.Time {
	return origin.Add(time.Duration(seconds * float64(time.Second)))
}

// A route of a made-up provider at the address
func routeAt(address string) provider.Route {
	return provider.Route{Provider: "acme", Model: "acme/fast-1", BaseURL: address}
}

var acme = routeAt("https://api.acme.test/v1")

// The prompt of session s1 at generation 0 on the route
func liveOn(route provider.Route) Witness {
	return Witness{Session: "s1", Route: RouteOf(route)}
}

// A request with cache markers asking for the tier, sent at the moment
func markedAt(seconds float64, tier string) *provider.Sent {
	return &provider.Sent{At: at(seconds), Attempt: provider.Attempt{Marked: true, Marker: tier}}
}

// A request with no cache markers, sent at the moment
func automaticAt(seconds float64, tier string) *provider.Sent {
	return &provider.Sent{At: at(seconds), Attempt: provider.Attempt{Tier: tier}}
}

// The tier, confidence and both ends of the window, the ends in seconds from origin, -1 for none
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
		t.Fatalf("the window is %s %s until %v, gone at %v; want %s %s until %v, gone at %v", gotTier, gotConfidence, gotGuaranteed,
			gotEstimated, tier, confidence, guaranteed, estimated)
	}
}

// A reply with marked writes split by tier proves the tier, and a read restarts it; a server that granted 5m where 1h was asked is
// believed (upstream test_anthropic_split_proves_the_tier_and_a_read_restarts_it)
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

// Writes to two tiers in one reply guarantee only the shorter, and the longer one is when the entry is gone
func TestMixedTiersInOneReplyGuaranteeOnlyTheShorter(t *testing.T) {
	t.Parallel()
	var k clock
	live := liveOn(acme)
	mixed := provider.Usage{Input: 5, Output: 1, CacheWrite: 6000, Writes: provider.Writes{2000, 0, 4000, 0}}
	k.fold(Fold{Usage: mixed, Route: acme, Sent: markedAt(1_000, "1h")}, live, nil, at(1_000))
	w := k.window(live)
	if len(w.Coverage) != 2 || !w.Coverage["5m"].Equal(at(1_300)) || !w.Coverage["1h"].Equal(at(4_600)) {
		t.Fatalf("the coverage is %v", w.Coverage)
	}
	expectEnds(t, w, "5m", Proven, 1_300, 4_600)
}

// An automatic cache's 12h write is fixed at the write, and a read only keeps the later of it and 30 minutes after the read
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
		t.Fatalf("near the 12h deadline a read keeps the entry until %v", guaranteed)
	}
}

// Every route without cache markers is one automatic cache declared at 30 minutes, which a read renews
func TestAnAutomaticCacheHoldsHalfAnHourRenewedByARead(t *testing.T) {
	t.Parallel()
	var k clock
	live := liveOn(acme)
	usage := provider.Usage{Input: 1000, Output: 2, CacheRead: 3000}
	k.fold(Fold{Usage: usage, Route: acme, Sent: automaticAt(1_000, "")}, live, nil, at(1_000))
	w := k.window(live)
	expectEnds(t, w, "30m", Declared, 2_800, 2_800)
	if !Cold(w, at(2_800)) || Cold(w, at(2_799)) || !Warm(w, at(2_799)) || Warm(w, at(2_800)) {
		t.Fatal("the window is not warm until its end and cold from it")
	}
	k.fold(Fold{Usage: usage, Route: acme, Sent: automaticAt(2_000, "")}, live, nil, at(2_000))
	expectEnds(t, k.window(live), "30m", Declared, 3_800, 3_800)
}

// The cache lives at the whole route: another port, path or scheme is another cache, a final slash is the same one, a compaction kills it,
// and a reply with no cache activity leaves the window standing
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
		t.Fatalf("after a compaction the window is %s for %q", w.Confidence, w.Reason)
	}
	for _, moved := range []string{"http://203.0.113.5:8001/v1", "http://203.0.113.5:8000/other/v1", "https://203.0.113.5:8000/v1"} {
		if w := k.window(liveOn(routeAt(moved))); w.Confidence != Unsure || w.Reason != reasonRouteChanged {
			t.Errorf("at %s the window is %s for %q", moved, w.Confidence, w.Reason)
		}
	}
	for _, same := range []string{"http://203.0.113.5:8000/v1/", "HTTP://203.0.113.5:8000/v1", "http://203.0.113.5:8000/v1#frag"} {
		if w := k.window(liveOn(routeAt(same))); w.Confidence != Declared {
			t.Errorf("at %s the window is %s for %q", same, w.Confidence, w.Reason)
		}
	}
	other := live
	other.Session = "s2"
	if w := k.window(other); w.Reason != reasonRotated {
		t.Fatalf("for another session the window is %s for %q", w.Confidence, w.Reason)
	}
	if event := k.fold(Fold{Usage: provider.Usage{Input: 10, Output: 1}, Route: route, Sent: markedAt(1_200, "5m")}, live, nil,
		at(1_200)); event != nil {
		t.Fatalf("a reply with no cache activity made %+v", event)
	}
	expectEnds(t, k.window(live), "5m", Declared, 1_300, 1_300)
}

// The longest tier a route keeps clamps what a marked request declares, and is named as the reason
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
			t.Errorf("%s asked under a %q ceiling is declared for %q", c.asked, c.ceiling, w.Reason)
		}
	}
}

// A keep-alive's reply that lands after a rewrite of the prompt is stamped with the prompt it was armed on, so it never revives the window
// of the rewritten one
func TestADelayedReplyKeepsItsArmTimeWitness(t *testing.T) {
	t.Parallel()
	var k clock
	live := liveOn(acme)
	armed := live
	read := provider.Usage{CacheRead: 4096}
	k.fold(Fold{Usage: read, Route: acme, Sent: markedAt(1_000, "1h"), Witness: &armed}, live, nil, at(1_000))
	if w := k.window(live); w.Confidence != Declared {
		t.Fatalf("an unchanged prompt's keep-alive gives %s", w.Confidence)
	}
	live.Generation++
	k.fold(Fold{Usage: read, Route: acme, Sent: markedAt(1_100, "1h"), Witness: &armed}, live, nil, at(1_100))
	if w := k.window(live); w.Confidence != Unsure || w.Reason != reasonCompacted {
		t.Fatalf("a keep-alive of the prompt before a rewrite gives %s for %q", w.Confidence, w.Reason)
	}
}

// The live or cold indicator ends with the window: unknown before any cache, live until the estimated end pushed on by a keep-alive in
// flight, cold at once when the next request writes the prefix again, and unknown when the store could not be read
func TestWarmUntilReadsLiveThenCold(t *testing.T) {
	t.Parallel()
	if _, state := WarmUntil(nil, time.Time{}); state != Unknown {
		t.Fatalf("no window reads %v", state)
	}
	var k clock
	live := liveOn(acme)
	write := provider.Usage{Input: 5, CacheWrite: 4096, Writes: provider.Writes{4096, 0, 0, 0}}
	k.fold(Fold{Usage: write, Route: acme, Sent: markedAt(1_000, "5m")}, live, nil, at(1_000))
	if end, state := WarmUntil(k.window(live), time.Time{}); state != Live || !end.Equal(at(1_300)) {
		t.Fatalf("a 5m write reads %v until %v", state, end)
	}
	if end, state := WarmUntil(k.window(live), at(1_250)); state != Live || !end.Equal(at(1_550)) {
		t.Fatalf("with a keep-alive in flight the window reads %v until %v", state, end)
	}
	compacted, moved, rotated, unread := live, liveOn(routeAt("https://proxy.example/v1")), live, live
	compacted.Generation, rotated.Session, unread.Generation = 1, "s2", StorageUnavailable
	for name, witness := range map[string]Witness{"compacted": compacted, "moved": moved, "rotated": rotated} {
		if end, state := WarmUntil(k.window(witness), time.Time{}); state != Gone || !end.IsZero() {
			t.Errorf("%s reads %v until %v", name, state, end)
		}
	}
	if _, state := WarmUntil(k.window(unread), time.Time{}); state != Unknown {
		t.Errorf("an unread generation reads %v", state)
	}
	if _, state := WarmUntil((&clock{}).window(live), time.Time{}); state != Unknown {
		t.Errorf("a clock never restored reads %v", state)
	}
}

// A rewrite of the history breaks no cache once the route changed or a proven or declared window is past its end with no keep-alive
// awaiting its reply
func TestColdAtNeedsAProvenEndAndNoKeepAliveInFlight(t *testing.T) {
	t.Parallel()
	var k clock
	live := liveOn(acme)
	k.fold(Fold{Usage: provider.Usage{Input: 5, CacheWrite: 4096}, Route: acme, Sent: markedAt(1_000, "5m")}, live, nil, at(1_000))
	w := k.window(live)
	if coldAt(w, time.Time{}, at(1_299)) || !coldAt(w, time.Time{}, at(1_300)) || coldAt(w, at(1_290), at(1_400)) {
		t.Fatal("the window is cold before its end, or not after, or with a keep-alive in flight")
	}
	if !coldAt(k.window(liveOn(routeAt("https://proxy.example/v1"))), at(1_290), at(1_000)) {
		t.Fatal("a changed route does not read cold")
	}
	assumed := &Window{Confidence: Assumed, Estimated: at(1_300)}
	if coldAt(assumed, time.Time{}, at(9_000)) || coldAt(nil, time.Time{}, at(9_000)) {
		t.Fatal("an assumed or missing window reads cold")
	}
}

// A stored clock reads back as it was written, any other text holds no event, and a stored window is checked against the session, its
// generation and its saved route
func TestAStoredClockReadsBackAndIsChecked(t *testing.T) {
	t.Parallel()
	var k clock
	live := liveOn(acme)
	event := k.fold(Fold{Usage: provider.Usage{Input: 5, CacheWrite: 6000, Writes: provider.Writes{2000, 0, 4000, 0}}, Route: acme,
		Sent: markedAt(1_000, "1h"), Upstream: "up-1", Ceiling: "1h"}, live, nil, at(1_000))
	back, ok := ParseEvent(event.JSON())
	if !ok || back.Route != event.Route || back.Tier != event.Tier || back.Confidence != event.Confidence || !back.Guaranteed.Equal(event.Guaranteed) ||
		!back.Estimated.Equal(event.Estimated) || len(back.Coverage) != 2 || back.Upstream != "up-1" || back.Ceiling != "1h" || back.Session != "s1" {
		t.Fatalf("the event read back is %+v, written %+v", back, event)
	}
	for _, text := range []string{"", "{}", "null", "[]", `{"route":["a","b","c"]}`, "not json", event.JSON()[:20]} {
		if _, ok := ParseEvent(text); ok {
			t.Errorf("%q reads as an event", text)
		}
	}
	if w := StoredWindow(event.JSON(), "s1", 0, acme); w.Confidence != Proven {
		t.Fatalf("the stored window is %s for %q", w.Confidence, w.Reason)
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
			t.Errorf("for %s the stored window is %s for %q", name, w.Confidence, w.Reason)
		}
	}
	// A saved route that names only some parts is checked on those alone
	if w := StoredWindow(event.JSON(), "s1", 0, provider.Route{Model: "acme/fast-1"}); w.Confidence != Proven {
		t.Fatalf("a partly saved route gives %s for %q", w.Confidence, w.Reason)
	}
}

// A chat whose stored clock was never written assumes a window from its newest reply that never acts as proven, and a missing store keeps
// nothing known
func TestARestoredClockWithoutAnEventIsAssumed(t *testing.T) {
	t.Parallel()
	live := liveOn(acme)
	var none clock
	none.restore(nil, Fallback{}, "s1")
	if w := none.window(live); w != nil {
		t.Fatalf("a session that never touched a cache has the window %+v", w)
	}
	var assumed clock
	assumed.restore(&sessions.CacheClock{LastAssistant: at(1_000)}, Fallback{Route: RouteOf(acme), Marked: true, Tier: "1h"}, "s1")
	w := assumed.window(live)
	expectEnds(t, w, "1h", Assumed, -1, 4_600)
	if Warm(w, at(1_001)) || coldAt(w, time.Time{}, at(9_000)) {
		t.Fatal("an assumed window reads certainly warm or certainly cold")
	}
	var automatic clock
	automatic.restore(&sessions.CacheClock{LastAssistant: at(1_000)}, Fallback{Route: RouteOf(acme)}, "s1")
	expectEnds(t, automatic.window(live), "30m", Assumed, -1, 2_800)
	// A stored event wins over the fallback, and the clock is read once
	var stored clock
	text := (&Event{Route: RouteOf(acme), Destination: RouteOf(acme), Class: classMarked, Sent: at(1_000), Write: 10, Tier: "5m",
		Confidence: Declared, Coverage: map[string]time.Time{"5m": at(1_300)}, Guaranteed: at(1_300), Estimated: at(1_300)}).JSON()
	stored.restore(&sessions.CacheClock{Text: text, LastAssistant: at(5_000)}, Fallback{Route: RouteOf(acme), Marked: true, Tier: "1h"}, "s1")
	expectEnds(t, stored.window(live), "5m", Declared, 1_300, 1_300)
	stored.restore(&sessions.CacheClock{LastAssistant: at(9_000)}, Fallback{Route: RouteOf(acme), Marked: true, Tier: "1h"}, "s1")
	expectEnds(t, stored.window(live), "5m", Declared, 1_300, 1_300)
}

// A route on this machine drops its cache when its server unloads the model, counted from the reply, and holds no end without one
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
		t.Fatalf("a local route that never unloads reads %v", state)
	}
}

// The tier a request's writes go to before its reply: declared by markers under the ceiling, none for an automatic cache or no write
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
			t.Errorf("a request %+v under %q writing %d declares %q, want %q", c.sent, c.ceiling, c.writes, got, c.want)
		}
	}
}

// What a keep-alive costs against the rewrite it prevents, the numbers of upstream's tests (rates in USD per million tokens)
func TestAKeepAlivePaysOnlyBelowTheRewriteItPrevents(t *testing.T) {
	t.Parallel()
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-12 }
	big := provider.Price{Input: "5", Output: "25", CacheRead: "0.5", CacheWrite: "6.25"}
	d := Evaluate(big, 100_000, 0, 0, 0, 1)
	if math.Round(d.Warm*1e4)/1e4 != 0.05 || math.Round(d.Miss*1e4)/1e4 != 0.575 || d.Action != warmAction || !d.Available || !d.Within {
		t.Fatalf("100k cached tokens give %+v", d)
	}
	// A refresh sends the uncached tail again at the input rate
	d = Evaluate(big, 10_000, 110_000, 0, 0, 1)
	if !near(d.Warm, 10_000*0.5e-6+110_000*5e-6+25e-6) || d.Action != stopAction {
		t.Fatalf("a small prefix behind a large tail gives %+v", d)
	}
	// No dollar floor, but no entry below the cacheable minimum
	cheap := provider.Price{Input: "0.09", Output: "0.18", CacheRead: "0.018", CacheWrite: "0.09"}
	if d := Evaluate(cheap, 20_000, 0, 0, 0, 1); d.Action != warmAction {
		t.Fatalf("a cheap route gives %+v", d)
	}
	if d := Evaluate(cheap, 900, 0, 0, 0, 1); d.Action != stopAction || d.Available || d.Reason() != "cache economics unavailable" {
		t.Fatalf("a prefix below the minimum gives %+v", d)
	}
	// A per-request fee is part of what a refresh costs
	if d := Evaluate(provider.Price{Input: "5", Output: "25", CacheRead: "0.5", CacheWrite: "6.25", Request: "0"}, 120_000, 3, 0, 0, 1); d.Action != warmAction {
		t.Fatalf("no fee gives %+v", d)
	}
	if d := Evaluate(provider.Price{Input: "5", Output: "25", CacheRead: "0.5", CacheWrite: "6.25", Request: "5"}, 120_000, 3, 0, 0, 1); d.Action != stopAction {
		t.Fatalf("a five dollar fee gives %+v", d)
	}
	// What was spent plus the next refresh may not pass the rewrite
	d = Evaluate(big, 120_000, 0, 0, 0, 1)
	affordable := math.Floor(d.Miss / d.Warm)
	if within := Evaluate(big, 120_000, 0, (affordable-1)*d.Warm, 0, 1); within.Action != warmAction {
		t.Fatalf("the refresh within the rewrite gives %+v", within)
	}
	if over := Evaluate(big, 120_000, 0, affordable*d.Warm, 0, 1); over.Action != stopAction || over.Within ||
		over.Reason() != "refreshes would cost more than the cache write they prevent" {
		t.Fatalf("the refresh past the rewrite gives %+v", over)
	}
	// What the last refresh was billed is the least the next one reserves
	if d := Evaluate(big, 100_000, 0, 0, 0.3, 1); !near(d.Warm, 0.3) {
		t.Fatalf("a refresh billed at 0.3 reserves %v", d.Warm)
	}
	// Without a write rate the rewrite is billed as input; a price not stated, or not a number, counts as nothing
	if d := Evaluate(provider.Price{Input: "5", CacheRead: "0.5"}, 100_000, 0, 0, 0, 0); !near(d.Miss, 0.45) || d.Action != warmAction {
		t.Fatalf("a route with no write rate gives %+v", d)
	}
	for _, rate := range []string{"", "NaN", "Inf", "-Inf", "free"} {
		if d := Evaluate(provider.Price{Input: rate, CacheRead: rate, CacheWrite: rate}, 100_000, 0, 0, 0, 1); d.Available || d.Action != stopAction {
			t.Errorf("rates of %q give %+v", rate, d)
		}
	}
	// Above the threshold every token takes the higher rates
	tiered := provider.Price{Input: "5", CacheRead: "0.5", CacheWrite: "6.25", Threshold: 200_000,
		Above: &provider.Price{Input: "10", CacheRead: "1", CacheWrite: "12.5"}}
	if d := Evaluate(tiered, 150_000, 60_000, 0, 0, 0); !near(d.Warm, 150_000*1e-6+60_000*10e-6) || !near(d.Miss, 150_000*12.5e-6-150_000*1e-6) {
		t.Fatalf("a prompt above the threshold gives %+v", d)
	}
	if d := Evaluate(tiered, 150_000, 50_000, 0, 0, 0); !near(d.Warm, 150_000*0.5e-6+50_000*5e-6) {
		t.Fatalf("a prompt at the threshold gives %+v", d)
	}
}

// Writes kept an hour or longer are priced at their own rate, else twice the input rate, the rates above the threshold too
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
			t.Errorf("%+v writes long at %q, want %q", c.price, got, c.want)
		}
	}
	above := longWrites(provider.Price{Input: "3", Threshold: 200_000, Above: &provider.Price{Input: "6"}})
	if above.Above == nil || above.Above.CacheWrite != "12" {
		t.Fatalf("the rates above the threshold write long at %+v", above.Above)
	}
}

// A keep-alive goes at 5/6 of the entry's life, never closer than ten seconds to its end, and an entry of ten seconds or less is not kept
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
			t.Errorf("an entry of %s is kept after %s (%v), want %s (%v)", c.life, delay, ok, c.delay, c.ok)
		}
	}
}

// Where a sent request stopped extending the one answered before: none while it extends it, the kind of the first piece it changed,
// truncated when shorter, and cache marker moves and key order change nothing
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
			t.Errorf("%s diverges at %q, want %q", c.body, got, c.want)
		}
	}
	if Diverged(nil, previous) != "unknown" || Pieces([]byte("[1]")) != nil || Pieces([]byte("nope")) != nil {
		t.Fatal("nothing to compare against, or a body that is no object, reads as a prompt")
	}
}
