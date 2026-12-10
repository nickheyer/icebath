package sessions

import (
	"database/sql"
	"errors"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// The two routes most usage tests bill, each with a model, a provider, a base URL and a billing mode
var (
	routeA = sessions.BillingRoute{Model: "model-a", HasModel: true, Provider: "prov-a", BaseURL: "https://a.example", Mode: "plan"}
	routeB = sessions.BillingRoute{Model: "model-b", HasModel: true, Provider: "prov-b", BaseURL: "https://b.example", Mode: "included"}
)

// usageStore opens a store for a usage test. The store's usage writer stops when the test ends, before its folder goes
func usageStore(t *testing.T) *store {
	t.Helper()
	st, _ := openTestStore(t, t.TempDir())
	t.Cleanup(func() { st.stopUsage(true) })
	return st
}

// usageSession makes a session on the default profile with the source cli and the model, none when empty, and returns its id
func usageSession(t *testing.T, st *store, model string) string {
	t.Helper()
	created, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: "cli", Model: model})
	if err != nil {
		t.Fatal(err)
	}
	return created.GetId()
}

// usageCall is one main loop delta on the route with the input and output tokens, the calls and the estimate
func usageCall(route sessions.BillingRoute, input, output, calls int64, estimated float64) sessions.UsageDelta {
	return sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: input, Output: output}, Calls: calls, Estimated: estimated, Route: &route}
}

// queue queues the deltas for the session in order and fails the test when the store refuses one
func queue(t *testing.T, st *store, id string, deltas ...sessions.UsageDelta) {
	t.Helper()
	for _, delta := range deltas {
		if err := st.QueueUsage(t.Context(), id, delta); err != nil {
			t.Fatal(err)
		}
	}
}

// flushed drains the usage queue and fails the test unless every delta queued before landed
func flushed(t *testing.T, st *store) {
	t.Helper()
	if !st.FlushUsage(t.Context(), time.Minute) {
		t.Fatal("the usage queue did not drain")
	}
}

// parkUsage holds the usage writer off, as a stop does once the writer it waited for ended: a delta queued waits and starts no writer, so it
// lands only when a drain applies it. A writer that runs ends first, once it emptied the queue
func parkUsage(t *testing.T, st *store) {
	t.Helper()
	q := &st.usage
	q.mu.Lock()
	q.stopping = true
	done := q.done
	q.wake()
	q.mu.Unlock()
	if done != nil {
		<-done
	}
}

// waitingUsage returns how many deltas wait in the usage queue
func waitingUsage(st *store) int {
	st.usage.mu.Lock()
	defer st.usage.mu.Unlock()
	return len(st.usage.waiting)
}

// accountOf reads the accounting of the session row without draining the usage queue, the fields between bars: the five token counters,
// the calls, the estimate and the billed cost in millionths of a dollar, the cost status, source and pricing version, and the model and
// billing route. An unset field reads as -
func accountOf(t *testing.T, st *store, id string) string {
	t.Helper()
	return fencedText(t, st, `SELECT input_tokens || '|' || output_tokens || '|' || cache_read_tokens || '|' || cache_write_tokens || '|' ||
		reasoning_tokens || '|' || api_call_count || '|' || COALESCE(CAST(ROUND(estimated_cost_usd * 1000000) AS INTEGER), '-') || '|' ||
		COALESCE(CAST(ROUND(actual_cost_usd * 1000000) AS INTEGER), '-') || '|' || COALESCE(cost_status, '-') || '|' ||
		COALESCE(cost_source, '-') || '|' || COALESCE(pricing_version, '-') || '|' || COALESCE(model, '-') || '|' ||
		COALESCE(billing_provider, '-') || '|' || COALESCE(billing_base_url, '-') || '|' || COALESCE(billing_mode, '-')
		FROM sessions WHERE id = ?`, id)
}

// routeOf returns the recent route of the session as its model, provider, base URL, mode and calls between bars, none when it has none
func routeOf(t *testing.T, st *store, id string) string {
	t.Helper()
	recent, err := st.RecentRoute(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if recent == nil {
		return "none"
	}
	r := recent.Route
	if !r.HasModel {
		t.Errorf("the recent route of %s names no model", id)
	}
	return strings.Join([]string{r.Model, r.Provider, r.BaseURL, r.Mode, strconv.FormatInt(recent.Calls, 10)}, "|")
}

// sessionRows counts the rows of the session id
func sessionRows(t *testing.T, st *store, id string) string {
	t.Helper()
	return fencedText(t, st, `SELECT COUNT(*) FROM sessions WHERE id = ?`, id)
}

// near reports whether two costs agree to a millionth of a dollar
func near(a, b float64) bool {
	return math.Abs(a-b) < 1e-6
}

// QueueUsage refuses an empty id and a delta Validate refuses with invalid_params, and queues neither
func TestQueueUsageRefusesBeforeQueueing(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	id := usageSession(t, st, "")
	nan := math.NaN()
	for _, bad := range []struct {
		id    string
		delta sessions.UsageDelta
	}{
		{"", usageCall(routeA, 1, 1, 1, 0)},
		{id, sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: -1}}},
		{id, sessions.UsageDelta{Tokens: sessions.TokenCounts{CacheWrite: -1}}},
		{id, sessions.UsageDelta{Calls: -1}},
		{id, sessions.UsageDelta{Estimated: math.Inf(1)}},
		{id, sessions.UsageDelta{Actual: &nan}},
	} {
		if err := st.QueueUsage(t.Context(), bad.id, bad.delta); !invalidParams(err) {
			t.Errorf("QueueUsage(%q, %+v) answered %v, want invalid_params", bad.id, bad.delta, err)
		}
	}
	st.usage.mu.Lock()
	queued := st.usage.queued
	st.usage.mu.Unlock()
	if queued != 0 || waitingUsage(st) != 0 {
		t.Errorf("the refusals queued %d deltas", queued)
	}
	if got := accountOf(t, st, id); got != "0|0|0|0|0|0|-|-|-|-|-|-|-|-|-" {
		t.Errorf("the refusals wrote %s", got)
	}
}

// One delta lands every counter and cost on the session row and its attribution row, and three identical deltas triple them
func TestOneDeltaLandsEveryField(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	id := usageSession(t, st, "")
	actual := 0.4
	queue(t, st, id, sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: 10, Output: 5, CacheRead: 2, CacheWrite: 1, Reasoning: 3},
		Calls: 1, Estimated: 0.5, Actual: &actual, CostStatus: "final", CostSource: "api", PricingVersion: "pv-2026-01", Route: &routeA})
	flushed(t, st)
	if got := accountOf(t, st, id); got != "10|5|2|1|3|1|500000|400000|final|api|pv-2026-01|model-a|prov-a|https://a.example|plan" {
		t.Errorf("one delta reads %s", got)
	}
	if got := routeOf(t, st, id); got != "model-a|prov-a|https://a.example|plan|1" {
		t.Errorf("the recent route is %s", got)
	}
	other := usageSession(t, st, "")
	for range 3 {
		queue(t, st, other, usageCall(routeA, 10, 4, 1, 0.25))
	}
	flushed(t, st)
	if got := accountOf(t, st, other); !strings.HasPrefix(got, "30|12|0|0|0|3|750000|-|") {
		t.Errorf("three deltas read %s", got)
	}
	if got := routeOf(t, st, other); got != "model-a|prov-a|https://a.example|plan|3" {
		t.Errorf("the recent route after three deltas is %s", got)
	}
}

// A delta with only a billed cost adds the cost to the session and no counter, and with no usage it makes no attribution row
func TestCostOnlyDeltaLandsOnTheSession(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	id := usageSession(t, st, "")
	billed := 0.9
	queue(t, st, id, sessions.UsageDelta{Actual: &billed, Route: &routeA})
	flushed(t, st)
	if got := accountOf(t, st, id); got != "0|0|0|0|0|0|0|900000|-|-|-|model-a|prov-a|https://a.example|plan" {
		t.Errorf("a cost-only delta reads %s", got)
	}
	if got := routeOf(t, st, id); got != "none" {
		t.Errorf("a cost-only delta made the recent route %s", got)
	}
}

// Deltas queued and drained once leave the session exactly as the same deltas each drained on its own: the route switches, the cost
// statuses and a run of deltas without a billed cost come out the same, so a merge of adjacent deltas can't be told apart
func TestDeltasDrainedOnceEqualTheSameDrainedOneByOne(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	batched, sequential := usageSession(t, st, ""), usageSession(t, st, "")
	with := func(d sessions.UsageDelta, status, source, pricing string, billed *float64) sessions.UsageDelta {
		d.CostStatus, d.CostSource, d.PricingVersion, d.Actual = status, source, pricing, billed
		return d
	}
	billed := 0.55
	deltas := []sessions.UsageDelta{
		with(usageCall(routeA, 10, 1, 1, 0.10), "estimated", "table", "", nil),
		with(usageCall(routeA, 20, 2, 1, 0), "estimated", "table", "", nil),
		with(usageCall(routeA, 30, 3, 1, 0.30), "final", "api", "pv-1", nil),
		with(usageCall(routeB, 40, 4, 1, 0), "final", "api", "", nil),
		with(usageCall(routeB, 50, 5, 1, 0), "final", "api", "", nil),
		with(usageCall(routeA, 60, 6, 2, 0.60), "final", "api", "", &billed),
	}
	parkUsage(t, st)
	queue(t, st, batched, deltas...)
	flushed(t, st)
	for _, delta := range deltas {
		queue(t, st, sequential, delta)
		flushed(t, st)
	}
	one, other := accountOf(t, st, batched), accountOf(t, st, sequential)
	if one != other {
		t.Errorf("drained once %s, one by one %s", one, other)
	}
	if one != "210|21|0|0|0|7|1000000|550000|final|api|pv-1|model-a|prov-a|https://a.example|plan" {
		t.Errorf("the deltas read %s", one)
	}
	if a, b := routeOf(t, st, batched), routeOf(t, st, sequential); a != b || a != "model-a|prov-a|https://a.example|plan|5" {
		t.Errorf("the recent routes are %s and %s", a, b)
	}
}

// Deltas drained together leave the attribution rows as the same deltas drained one by one also where one of two adjacent deltas has no
// usage, such as a billed cost alone, and where their estimates cancel out: an attribution row counts only a delta with usage, so such
// deltas never merge
func TestMergedDeltasKeepTheAttributionOfEachDelta(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	billed := 0.9
	rows := func(id string) string {
		return fencedText(t, st, `SELECT COALESCE(group_concat(model || '|' || billing_provider || '|' || api_call_count || '|' || input_tokens || '|' ||
			CAST(ROUND(estimated_cost_usd * 1000000) AS INTEGER) || '|' || CAST(ROUND(actual_cost_usd * 1000000) AS INTEGER), ' '), '')
			FROM (SELECT * FROM session_model_usage WHERE session_id = ? ORDER BY rowid)`, id)
	}
	for _, c := range []struct {
		name   string
		deltas []sessions.UsageDelta
		want   string
	}{
		{"a billed cost alone, then tokens", []sessions.UsageDelta{{Actual: &billed, Route: &routeA}, usageCall(routeA, 10, 0, 1, 0)},
			"model-a|prov-a|1|10|0|0"},
		{"estimates that cancel out", []sessions.UsageDelta{usageCall(routeA, 0, 0, 0, 0.5), usageCall(routeA, 0, 0, 0, -0.5)},
			"model-a|prov-a|0|0|0|0"},
	} {
		batched, sequential := usageSession(t, st, ""), usageSession(t, st, "")
		parkUsage(t, st)
		queue(t, st, batched, c.deltas...)
		flushed(t, st)
		for _, delta := range c.deltas {
			queue(t, st, sequential, delta)
			flushed(t, st)
		}
		if one, other := accountOf(t, st, batched), accountOf(t, st, sequential); one != other {
			t.Errorf("%s: drained together the session reads %s, one by one %s", c.name, one, other)
		}
		if one, other := rows(batched), rows(sequential); one != other || one != c.want {
			t.Errorf("%s: drained together the attribution reads %q, one by one %q, want %q", c.name, one, other, c.want)
		}
	}
}

// The writer applies deltas in queue order, so the route queued last is the recent route, and one queue carries the deltas of several
// sessions, each session seeing its own in order
func TestQueueOrderDecidesTheRecentRoute(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	ab, ba := usageSession(t, st, ""), usageSession(t, st, "")
	queue(t, st, ab, usageCall(routeA, 1000, 5, 1, 0), usageCall(routeB, 1, 5, 1, 0))
	queue(t, st, ba, usageCall(routeB, 1, 5, 1, 0), usageCall(routeA, 1000, 5, 1, 0))
	first, second := usageSession(t, st, ""), usageSession(t, st, "")
	queue(t, st, first, usageCall(routeA, 1, 0, 1, 0))
	queue(t, st, second, usageCall(routeB, 2, 0, 1, 0))
	queue(t, st, first, usageCall(routeB, 4, 0, 1, 0))
	queue(t, st, second, usageCall(routeA, 8, 0, 1, 0))
	flushed(t, st)
	if got := routeOf(t, st, ab); !strings.HasPrefix(got, "model-b|") {
		t.Errorf("a then b made %s recent", got)
	}
	if got := routeOf(t, st, ba); !strings.HasPrefix(got, "model-a|") {
		t.Errorf("b then a made %s recent", got)
	}
	if got := accountOf(t, st, first); !strings.HasPrefix(got, "5|0|0|0|0|2|") {
		t.Errorf("the first session reads %s", got)
	}
	if got := accountOf(t, st, second); !strings.HasPrefix(got, "10|0|0|0|0|2|") {
		t.Errorf("the second session reads %s", got)
	}
	if a, b := routeOf(t, st, first), routeOf(t, st, second); !strings.HasPrefix(a, "model-b|") || !strings.HasPrefix(b, "model-a|") {
		t.Errorf("the recent routes are %s and %s", a, b)
	}
}

// A drain with nothing queued reports true at once, also with no time to wait, and writes nothing
func TestEmptyDrainReportsTrue(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	id := usageSession(t, st, "")
	if !st.FlushUsage(t.Context(), sessions.UsageFlushWait) || !st.FlushUsage(t.Context(), 0) {
		t.Fatal("an empty drain reported false")
	}
	if got := accountOf(t, st, id); got != "0|0|0|0|0|0|-|-|-|-|-|-|-|-|-" {
		t.Errorf("an empty drain wrote %s", got)
	}
	if got := routeOf(t, st, id); got != "none" {
		t.Errorf("a fresh session has the recent route %s", got)
	}
}

// Callers queueing into one session at once lose nothing: two callers on routes that alternate so nothing merges, and a storm of eight
// callers on one route, each sum exactly, and every attribution row holds exactly its calls
func TestConcurrentCallersSumExactly(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	two := usageSession(t, st, "")
	const rounds = 25
	var wg sync.WaitGroup
	drained := make([]bool, 2)
	for lane := range 2 {
		wg.Go(func() {
			for i := range rounds {
				route := routeB
				if i%2 == lane {
					route = routeA
				}
				if err := st.QueueUsage(t.Context(), two, usageCall(route, 1, 1, 1, 0.01)); err != nil {
					t.Error(err)
				}
			}
			drained[lane] = st.FlushUsage(t.Context(), time.Minute)
		})
	}
	wg.Wait()
	if !drained[0] || !drained[1] {
		t.Fatalf("the callers' drains reported %v", drained)
	}
	if got := accountOf(t, st, two); !strings.HasPrefix(got, "50|50|0|0|0|50|500000|") {
		t.Errorf("two callers read %s", got)
	}
	if got := routeOf(t, st, two); !strings.HasSuffix(got, "|25") {
		t.Errorf("the recent route of two callers is %s", got)
	}

	storm := usageSession(t, st, "")
	stormRoute := sessions.BillingRoute{Model: "model-storm", HasModel: true, Provider: "prov-storm"}
	const actors, each = 8, 20
	for range actors {
		wg.Go(func() {
			for range each {
				delta := sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: 3, Output: 2, Reasoning: 1}, Calls: 1, Estimated: 0.01,
					Route: &stormRoute}
				if err := st.QueueUsage(t.Context(), storm, delta); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	flushed(t, st)
	calls := actors * each
	want := strconv.Itoa(3*calls) + "|" + strconv.Itoa(2*calls) + "|0|0|" + strconv.Itoa(calls) + "|" + strconv.Itoa(calls) + "|" +
		strconv.Itoa(calls*10000) + "|"
	if got := accountOf(t, st, storm); !strings.HasPrefix(got, want) {
		t.Errorf("the storm reads %s, want it to begin %s", got, want)
	}
	if got := routeOf(t, st, storm); got != "model-storm|prov-storm|||"+strconv.Itoa(calls) {
		t.Errorf("the storm's recent route is %s", got)
	}
}

// The recent route is the route used last, not the busiest one, a different base URL keeps a row of its own, and of two rows used at the
// same moment the one made later wins
func TestRecentRouteIsTheLastUsedRoute(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	id := usageSession(t, st, "")
	a := sessions.BillingRoute{Model: "model-a", HasModel: true, Provider: "prov-a"}
	b := sessions.BillingRoute{Model: "model-b", HasModel: true, Provider: "prov-b"}
	queue(t, st, id, usageCall(a, 10, 0, 5, 0), usageCall(b, 1, 0, 2, 0))
	if got := routeOf(t, st, id); got != "model-b|prov-b|||2" {
		t.Errorf("the route used last is %s", got)
	}
	queue(t, st, id, usageCall(a, 1, 0, 1, 0))
	if got := routeOf(t, st, id); got != "model-a|prov-a|||6" {
		t.Errorf("the route used again is %s", got)
	}

	urls := usageSession(t, st, "")
	for _, c := range []struct {
		url   string
		calls int64
	}{{"https://u1", 2}, {"https://u2", 5}} {
		queue(t, st, urls, usageCall(sessions.BillingRoute{Model: "model-a", HasModel: true, Provider: "prov-a", BaseURL: c.url}, 1, 0, c.calls, 0))
	}
	if got := routeOf(t, st, urls); got != "model-a|prov-a|https://u2||5" {
		t.Errorf("two base URLs read %s", got)
	}

	tie := usageSession(t, st, "")
	for _, model := range []string{"a", "b", "a"} {
		queue(t, st, tie, sessions.UsageDelta{Calls: 1, Route: &sessions.BillingRoute{Model: model, HasModel: true, Provider: "p"}})
	}
	flushed(t, st)
	fencedExec(t, st, `UPDATE session_model_usage SET last_seen = 1700000000 WHERE session_id = ?`, tie)
	if got := routeOf(t, st, tie); got != "b|p|||1" {
		t.Errorf("of two rows used at once the recent route is %s", got)
	}
	if got := routeOf(t, st, "no-such-session"); got != "none" {
		t.Errorf("an unknown session has the recent route %s", got)
	}
}

// A delta whose write fails is logged and dropped and never reaches the caller, the session a delete retired is not made again, and the
// deltas after it still land. Once the store's close stopped the writer, a delta applies at once and the same failure comes back
func TestFailedDeltaIsLoggedAndDropped(t *testing.T) {
	t.Parallel()
	lines := logLines(t, "gone-session")
	st := usageStore(t)
	alive := usageSession(t, st, "")
	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at) VALUES ('gone-session', 1)`)
	queue(t, st, "gone-session", usageCall(routeA, 2, 0, 1, 0))
	queue(t, st, alive, usageCall(routeA, 3, 0, 1, 0))
	flushed(t, st)
	if !strings.Contains(lines.String(), `"session":"gone-session"`) {
		t.Errorf("the dropped delta logged %q", lines.String())
	}
	if got := sessionRows(t, st, "gone-session"); got != "0" {
		t.Errorf("the retired session has %s rows", got)
	}
	if got := accountOf(t, st, alive); !strings.HasPrefix(got, "3|0|") {
		t.Errorf("the delta after the dropped one reads %s", got)
	}
	st.stopUsage(true)
	var retired *fault.Retired
	if err := st.QueueUsage(t.Context(), "gone-session", usageCall(routeA, 2, 0, 1, 0)); !errors.As(err, &retired) {
		t.Errorf("a delta for a retired session after the close answered %v", err)
	}
}

// The row guard is a write of its own before the accounting: when the accounting of a delta fails, the delta is logged and dropped and
// no counter of it lands, while the model the guard filled from its route stays. Once the accounting can land again, the next delta adds
// to the counters as before
func TestAccountingFailureKeepsTheGuardRow(t *testing.T) {
	t.Parallel()
	lines := logLines(t, "s-guarded")
	st := usageStore(t)
	queue(t, st, "s-guarded", sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: 1}, Calls: 1})
	flushed(t, st)
	if got := accountOf(t, st, "s-guarded"); got != "1|0|0|0|0|1|0|-|-|-|-|-|-|-|-" {
		t.Fatalf("the first delta reads %s", got)
	}
	fencedExec(t, st, `CREATE TRIGGER usage_attribution_refused BEFORE INSERT ON session_model_usage
		BEGIN SELECT RAISE(ABORT, 'the attribution was refused for the test'); END`)
	queue(t, st, "s-guarded", sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: 7}, Calls: 2,
		Route: &sessions.BillingRoute{Model: "new", HasModel: true, Provider: "provider"}})
	flushed(t, st)
	if !strings.Contains(lines.String(), `"session":"s-guarded"`) {
		t.Errorf("the failed accounting logged %q", lines.String())
	}
	if got := accountOf(t, st, "s-guarded"); got != "1|0|0|0|0|1|0|-|-|-|-|new|-|-|-" {
		t.Errorf("after the failed accounting the session reads %s", got)
	}
	if got := fencedText(t, st, `SELECT COUNT(*) || '|' || SUM(api_call_count) || '|' || MIN(model) FROM session_model_usage
		WHERE session_id = 's-guarded'`); got != "1|1|unknown" {
		t.Errorf("the attribution rows read %s, want the first delta's alone", got)
	}
	fencedExec(t, st, `DROP TRIGGER usage_attribution_refused`)
	queue(t, st, "s-guarded", sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: 7}, Calls: 2})
	flushed(t, st)
	if got := accountOf(t, st, "s-guarded"); !strings.HasPrefix(got, "8|0|0|0|0|3|") {
		t.Errorf("the delta after the failure reads %s", got)
	}
}

// A delta for a session without a row makes the row with the delta's source and profile, or with the source unknown, which a later real
// source replaces with the surface. A row with a source of its own keeps it, merged deltas keep their source, and an unset model takes
// the model a route names even from a delta that accounts nothing
func TestDeltaMakesAMissingRowWithItsSource(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	read := func(id string) string {
		return fencedText(t, st, `SELECT source || '|' || surface || '|' || profile || '|' || created_by || '|' || conversation_id || '|' ||
			api_call_count FROM sessions WHERE id = ?`, id)
	}
	self := st.self()
	labelled := routeA
	queue(t, st, "ghost-source", sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: 3}, Calls: 1, Route: &labelled, Source: "Telegram",
		Profile: "work"})
	queue(t, st, "ghost", usageCall(routeA, 1, 0, 1, 0))
	flushed(t, st)
	if got := read("ghost-source"); got != "telegram|telegram|work|"+self+"|ghost-source|1" {
		t.Errorf("a ghost with a source reads %s", got)
	}
	if got := read("ghost"); got != "unknown|unknown|default|"+self+"|ghost|1" {
		t.Errorf("a ghost without a source reads %s", got)
	}
	sourced := usageCall(routeA, 1, 0, 1, 0)
	sourced.Source = "cli"
	queue(t, st, "ghost", sourced)
	flushed(t, st)
	if got := read("ghost"); got != "cli|cli|default|"+self+"|ghost|2" {
		t.Errorf("the ghost after a real source reads %s", got)
	}

	owned := usageSession(t, st, "")
	sourced.Source = "telegram"
	queue(t, st, owned, sourced)
	flushed(t, st)
	if got := read(owned); !strings.HasPrefix(got, "cli|cli|default|") {
		t.Errorf("a session with its own source reads %s", got)
	}

	parkUsage(t, st)
	first, second := usageCall(routeA, 1, 0, 1, 0), usageCall(routeA, 2, 0, 1, 0)
	first.Source, second.Source = "cli", "cli"
	queue(t, st, "merged-ghost", first, second)
	flushed(t, st)
	if got := read("merged-ghost"); got != "cli|cli|default|"+self+"|merged-ghost|2" {
		t.Errorf("a ghost of merged deltas reads %s", got)
	}

	empty := usageSession(t, st, "")
	queue(t, st, empty, sessions.UsageDelta{Route: &sessions.BillingRoute{HasModel: true, Provider: "prov", BaseURL: "https://api.example.test",
		Mode: "chat"}})
	flushed(t, st)
	if got := accountOf(t, st, empty); got != "0|0|0|0|0|0|0|-|-|-|-||-|-|-" {
		t.Errorf("a delta accounting nothing with an empty model reads %s", got)
	}
}

// A route with a provider and no model fills the unset billing fields and leaves the model alone, its attribution row takes the session's
// model, a set route stays, and a delta that accounts nothing fills nothing. An empty model fills an unset model with empty text and
// takes the session's model for its row
func TestRouteWithoutAModel(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	providerOnly := sessions.BillingRoute{Provider: "prov", BaseURL: "https://api.example.test", Mode: "chat"}
	emptyModel := providerOnly
	emptyModel.HasModel = true
	call := func(route sessions.BillingRoute) sessions.UsageDelta { return usageCall(route, 10, 2, 1, 0) }
	billing := func(id string) string {
		return fencedText(t, st, `SELECT COALESCE(model, '-') || '|' || COALESCE(billing_provider, '-') || '|' || COALESCE(billing_base_url, '-')
			|| '|' || COALESCE(billing_mode, '-') || '|' || api_call_count || '|' || input_tokens FROM sessions WHERE id = ?`, id)
	}
	for _, c := range []struct {
		name, model string
		stored      bool
		delta       sessions.UsageDelta
		billing     string
		recent      string
	}{
		{"a provider on a bare session", "", false, call(providerOnly), "-|prov|https://api.example.test|chat|1|10", "none"},
		{"a provider on a session with a model", "m0", false, call(providerOnly), "m0|prov|https://api.example.test|chat|1|10",
			"m0|prov|https://api.example.test|chat|1"},
		{"a provider on a stored route", "m0", true, call(providerOnly), "m0|stored|https://stored.test|chat|1|10",
			"m0|prov|https://api.example.test|chat|1"},
		{"a provider that accounts nothing", "", false, sessions.UsageDelta{Route: &providerOnly}, "-|-|-|-|0|0", "none"},
		{"an empty model on a bare session", "", false, call(emptyModel), "|prov|https://api.example.test|chat|1|10", "none"},
		{"an empty model on a session with a model", "m0", false, call(emptyModel), "m0|prov|https://api.example.test|chat|1|10",
			"m0|prov|https://api.example.test|chat|1"},
		{"an empty model that accounts nothing", "", false, sessions.UsageDelta{Route: &emptyModel}, "|-|-|-|0|0", "none"},
		{"an empty model alone", "", false, usageCall(sessions.BillingRoute{HasModel: true}, 1, 0, 1, 0), "|-|-|-|1|1", "none"},
	} {
		id := usageSession(t, st, c.model)
		if c.stored {
			if err := st.SetBillingRoute(t.Context(), id, "stored", "https://stored.test", nil); err != nil {
				t.Fatal(err)
			}
		}
		queue(t, st, id, c.delta)
		flushed(t, st)
		if got := billing(id); got != c.billing {
			t.Errorf("%s: the session reads %s, want %s", c.name, got, c.billing)
		}
		if got := routeOf(t, st, id); got != c.recent {
			t.Errorf("%s: the recent route is %s, want %s", c.name, got, c.recent)
		}
	}
}

// A delta projects its route onto the session row: a missing row is made with the delta's source and a row with a source keeps its own,
// a route fills an unset model even from a delta that accounts nothing, the first accounted delta replaces any model, and a delta without
// a route leaves the model as it is. An estimate of zero is the empty estimate, so it accounts nothing
func TestUsageProjectsTheRouteOntoTheSession(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	route := sessions.BillingRoute{Model: "m", HasModel: true, Provider: "p", BaseURL: "url", Mode: "api"}
	half := 0.5
	for _, initial := range []string{"missing", "null", "empty", "initial"} {
		for i, c := range []struct {
			name     string
			delta    sessions.UsageDelta
			accounts bool
		}{
			{"nothing", sessions.UsageDelta{Route: &route}, false},
			{"tokens", sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: 2}, Route: &route}, true},
			{"a call", sessions.UsageDelta{Calls: 1, Route: &route}, true},
			{"an estimate", sessions.UsageDelta{Estimated: 0.5, Route: &route}, true},
			{"a billed cost", sessions.UsageDelta{Actual: &half, Route: &route}, true},
			{"tokens without a route", sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: 2}}, true},
		} {
			id, want, source := "projected-"+initial+"-"+strconv.Itoa(i), "-", "cli"
			switch initial {
			case "missing":
				source = "telegram"
			case "null":
				id = usageSession(t, st, "")
				fencedExec(t, st, `UPDATE sessions SET model = NULL WHERE id = ?`, id)
			case "empty":
				id, want = usageSession(t, st, ""), ""
				fencedExec(t, st, `UPDATE sessions SET model = '' WHERE id = ?`, id)
			case "initial":
				id, want = usageSession(t, st, "initial"), "initial"
			}
			if c.delta.Route != nil && (want == "-" || c.accounts) {
				want = "m"
			}
			c.delta.Source = "telegram"
			queue(t, st, id, c.delta)
			flushed(t, st)
			if got := fencedText(t, st, `SELECT COALESCE(model, '-') || '|' || source FROM sessions WHERE id = ?`, id); got != want+"|"+source {
				t.Errorf("%s on a session with the model %s reads %s, want %s", c.name, initial, got, want+"|"+source)
			}
		}
	}
}

// Deltas that count no call keep replacing the session's model and provider while the session has counted none, and once a call is
// counted the model and provider stay, whatever model the session started with
func TestZeroCallDeltasReplaceTheModelUntilTheFirstCall(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	for _, initial := range []string{"null", "empty", "initial"} {
		id := usageSession(t, st, "initial")
		switch initial {
		case "null":
			fencedExec(t, st, `UPDATE sessions SET model = NULL WHERE id = ?`, id)
		case "empty":
			fencedExec(t, st, `UPDATE sessions SET model = '' WHERE id = ?`, id)
		}
		for _, step := range []struct {
			model string
			calls int64
			want  string
		}{{"a", 0, "a"}, {"b", 0, "b"}, {"c", 1, "c"}, {"d", 1, "c"}} {
			stepRoute := sessions.BillingRoute{Model: step.model, HasModel: true, Provider: "p" + step.model, BaseURL: "url", Mode: "api"}
			queue(t, st, id, sessions.UsageDelta{Calls: step.calls, Estimated: 0.5, Route: &stepRoute})
			flushed(t, st)
			if got := fencedText(t, st, `SELECT model || '|' || billing_provider FROM sessions WHERE id = ?`, id); got != step.want+"|p"+step.want {
				t.Errorf("from the model %s, after %s with %d calls the session reads %s", initial, step.model, step.calls, got)
			}
		}
	}
}

// A first accounted delta whose model and provider match the session's replaces nothing, so a route set before keeps its base URL and
// mode, which the delta only fills while unset
func TestFirstAccountedDeltaOnTheSessionRouteKeepsItsColumns(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	id := usageSession(t, st, "m")
	keep := "keep"
	if err := st.SetBillingRoute(t.Context(), id, "p", "keep", &keep); err != nil {
		t.Fatal(err)
	}
	queue(t, st, id, sessions.UsageDelta{Calls: 1, Route: &sessions.BillingRoute{Model: "m", HasModel: true, Provider: "p", BaseURL: "url",
		Mode: "api"}})
	flushed(t, st)
	if got := accountOf(t, st, id); !strings.HasSuffix(got, "|m|p|keep|keep") {
		t.Errorf("the session reads %s", got)
	}
}

// The first accounted delta on another model replaces the session's whole route, the base URL and the mode with the delta's, an empty
// one storing none, also when its provider and base URL are the ones the session stored
func TestFirstAccountedRouteReplacesEveryRouteField(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	apiKey := "api_key"
	for _, c := range []struct {
		name  string
		route sessions.BillingRoute
		want  string
	}{
		{"a fallback provider", sessions.BillingRoute{Model: "fallback", HasModel: true, Provider: "fallback-provider"},
			"fallback|fallback-provider|-|-"},
		{"another model on the stored route", sessions.BillingRoute{Model: "other", HasModel: true, Provider: "primary-provider",
			BaseURL: "https://primary.example/v1"}, "other|primary-provider|https://primary.example/v1|-"},
	} {
		id := usageSession(t, st, "primary")
		if err := st.SetBillingRoute(t.Context(), id, "primary-provider", "https://primary.example/v1", &apiKey); err != nil {
			t.Fatal(err)
		}
		queue(t, st, id, sessions.UsageDelta{Calls: 1, Route: &c.route})
		flushed(t, st)
		if got := accountOf(t, st, id); !strings.HasSuffix(got, "|"+c.want) {
			t.Errorf("%s: the session reads %s, want it to end %s", c.name, got, c.want)
		}
	}
}

// A cost alone is attributed to the route only when it is an estimate other than zero, a negative one included, and the attribution then
// counts no call. A billed cost alone lands on the session and is no usage. An empty delta starts the estimate at zero and leaves the
// billed cost unset, which only a billed figure sets
func TestCostOnlyDeltas(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	route := sessions.BillingRoute{Model: "m", HasModel: true, Provider: "p", BaseURL: "url", Mode: "api"}
	half, zero := 0.5, 0.0
	costs := func(id string) string {
		return fencedText(t, st, `SELECT COALESCE(CAST(ROUND(estimated_cost_usd * 1000000) AS INTEGER), '-') || '|' ||
			COALESCE(CAST(ROUND(actual_cost_usd * 1000000) AS INTEGER), '-') || '|' || input_tokens || '|' || api_call_count FROM sessions
			WHERE id = ?`, id)
	}
	for _, c := range []struct {
		name      string
		estimated float64
		actual    *float64
		recent    string
		costs     string
	}{
		{"an estimate", 0.5, nil, "m|p|url|api|0", "500000|-|0|0"},
		{"a negative estimate", -0.5, nil, "m|p|url|api|0", "-500000|-|0|0"},
		{"a zero estimate", 0, nil, "none", "0|-|0|0"},
		{"a billed cost", 0, &half, "none", "0|500000|0|0"},
		{"a zero billed cost", 0, &zero, "none", "0|0|0|0"},
	} {
		id := usageSession(t, st, "")
		queue(t, st, id, sessions.UsageDelta{Estimated: c.estimated, Actual: c.actual, Route: &route})
		flushed(t, st)
		if got := routeOf(t, st, id); got != c.recent {
			t.Errorf("%s: the recent route is %s, want %s", c.name, got, c.recent)
		}
		if got := costs(id); got != c.costs {
			t.Errorf("%s: the session's costs read %s, want %s", c.name, got, c.costs)
		}
	}
	fresh := usageSession(t, st, "")
	for i, step := range []struct {
		delta sessions.UsageDelta
		want  string
	}{{sessions.UsageDelta{}, "0|-|0|0"}, {sessions.UsageDelta{Estimated: 0.25}, "250000|-|0|0"}, {sessions.UsageDelta{}, "250000|-|0|0"}} {
		if i == 0 {
			if got := costs(fresh); got != "-|-|0|0" {
				t.Errorf("a fresh session's costs read %s", got)
			}
		}
		queue(t, st, fresh, step.delta)
		flushed(t, st)
		if got := costs(fresh); got != step.want {
			t.Errorf("after step %d the costs read %s, want %s", i, got, step.want)
		}
	}
}

// A delta with a task, such as the voice mode model's, counts in the session counters and fills the unset route, lands in its own
// attribution row that UsageByTask sums, and never becomes the recent route
func TestTaskDeltaCountsButNeverBecomesTheRecentRoute(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	id := usageSession(t, st, "")
	voice := usageCall(routeB, 7, 0, 2, 0)
	voice.Task = "voice_chat"
	queue(t, st, id, voice, usageCall(routeA, 1, 0, 1, 0))
	flushed(t, st)
	if got := accountOf(t, st, id); got != "8|0|0|0|0|3|0|-|-|-|-|model-b|prov-b|https://b.example|included" {
		t.Errorf("the session reads %s", got)
	}
	if got := routeOf(t, st, id); got != "model-a|prov-a|https://a.example|plan|1" {
		t.Errorf("the recent route is %s", got)
	}
	tasks, err := st.UsageByTask(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got := tasks["voice_chat"]; len(tasks) != 1 || got.Calls != 2 || got.Tokens.Input != 7 || got.Task != "voice_chat" {
		t.Errorf("the tasks read %+v", tasks)
	}
}

// SetBillingRoute drains the queue and then replaces the provider and base URL whatever the usage filled, and the mode only when one is
// given. The model, the settings, the stored prompt, the counters and the attribution stay. Later deltas never take a set route back, a
// route set before any accounted usage yields to the first delta that accounts usage and to no other, and an unknown session stays unknown
func TestSetBillingRoute(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := usageStore(t)
	created, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "cli", Model: "model-a",
		ModelConfig: `{"provider":"prov-a","yolo_mode":true}`})
	if err != nil {
		t.Fatal(err)
	}
	id := created.GetId()
	fencedExec(t, st, `INSERT INTO system_prompts (hash, prompt) VALUES ('stored-hash', 'stored prompt')`)
	fencedExec(t, st, `UPDATE sessions SET system_prompt_hash = 'stored-hash' WHERE id = ?`, id)
	parkUsage(t, st)
	queue(t, st, id, usageCall(routeA, 10, 5, 1, 0))
	mode := "subscription_included"
	if err := st.SetBillingRoute(ctx, id, "prov-b", "https://b.example", &mode); err != nil {
		t.Fatal(err)
	}
	if waitingUsage(st) != 0 {
		t.Error("SetBillingRoute left the queue undrained")
	}
	if got := accountOf(t, st, id); got != "10|5|0|0|0|1|0|-|-|-|-|model-a|prov-b|https://b.example|subscription_included" {
		t.Errorf("after the switch the session reads %s", got)
	}
	kept := fencedText(t, st, `SELECT model_config || '|' || system_prompt_hash FROM sessions WHERE id = ?`, id)
	if kept != `{"provider":"prov-a","yolo_mode":true}|stored-hash` {
		t.Errorf("the switch changed the settings or the prompt to %s", kept)
	}
	if got := routeOf(t, st, id); got != "model-a|prov-a|https://a.example|plan|1" {
		t.Errorf("the switch moved the recent route to %s", got)
	}
	route := func(id string) string {
		return fencedText(t, st, `SELECT COALESCE(billing_provider, '-') || '|' || COALESCE(billing_base_url, '-') || '|' ||
			COALESCE(billing_mode, '-') FROM sessions WHERE id = ?`, id)
	}

	modes := usageSession(t, st, "")
	plan, included := "plan", "included"
	for _, step := range []struct {
		provider, url string
		mode          *string
		want          string
	}{{"p1", "u1", &plan, "p1|u1|plan"}, {"p2", "u2", nil, "p2|u2|plan"}, {"p3", "u3", &included, "p3|u3|included"}, {"", "", nil, "-|-|included"}} {
		if err := st.SetBillingRoute(ctx, modes, step.provider, step.url, step.mode); err != nil {
			t.Fatal(err)
		}
		if got := route(modes); got != step.want {
			t.Errorf("the route reads %s, want %s", got, step.want)
		}
	}

	sticky := usageSession(t, st, "")
	queue(t, st, sticky, usageCall(routeA, 1, 0, 1, 0))
	if err := st.SetBillingRoute(ctx, sticky, "prov-set", "https://set.example", &plan); err != nil {
		t.Fatal(err)
	}
	queue(t, st, sticky, usageCall(routeB, 1, 0, 1, 0), usageCall(routeA, 1, 0, 1, 0))
	flushed(t, st)
	if got := route(sticky); got != "prov-set|https://set.example|plan" {
		t.Errorf("later deltas moved the set route to %s", got)
	}
	if got := routeOf(t, st, sticky); !strings.HasPrefix(got, "model-a|") {
		t.Errorf("the recent route after the set route is %s", got)
	}

	early := usageSession(t, st, "")
	if err := st.SetBillingRoute(ctx, early, "prov-set", "https://set.example", &plan); err != nil {
		t.Fatal(err)
	}
	none := 0.0
	queue(t, st, early, sessions.UsageDelta{Actual: &none, Route: &routeB})
	flushed(t, st)
	if got := route(early); got != "prov-set|https://set.example|plan" {
		t.Errorf("a delta accounting nothing moved the early route to %s", got)
	}
	queue(t, st, early, usageCall(routeB, 10, 5, 1, 0.01))
	flushed(t, st)
	if got := route(early); got != "prov-b|https://b.example|included" {
		t.Errorf("the first accounted delta left the early route %s", got)
	}

	if err := st.SetBillingRoute(ctx, "no-such-session", "p", "u", &plan); err != nil {
		t.Errorf("a route for an unknown session answered %v", err)
	}
	if got := sessionRows(t, st, "no-such-session"); got != "0" {
		t.Errorf("a route for an unknown session made %s rows", got)
	}
}

// auxCall is one helper call on the route with the input and output tokens, the calls and the estimate
func auxCall(route sessions.BillingRoute, input, output, calls int64, estimated float64) sessions.AuxiliaryCall {
	return sessions.AuxiliaryCall{Model: route.Model, Provider: route.Provider, BaseURL: route.BaseURL, Calls: calls, Estimated: estimated,
		Tokens: sessions.TokenCounts{Input: input, Output: output}}
}

// helperUsage records the helper call and fails the test when the store refuses it
func helperUsage(t *testing.T, st *store, id, task string, call sessions.AuxiliaryCall) {
	t.Helper()
	if err := st.AuxiliaryUsage(t.Context(), id, task, call); err != nil {
		t.Fatal(err)
	}
}

// tasksOf reads UsageByTask of the session as task, calls and input tokens per task, sorted by task
func tasksOf(t *testing.T, st *store, id string) string {
	t.Helper()
	tasks, err := st.UsageByTask(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if tasks == nil {
		t.Fatalf("UsageByTask of %q returned nil", id)
	}
	var out []string
	for _, task := range slices.Sorted(maps.Keys(tasks)) {
		used := tasks[task]
		if used.Task != task {
			t.Errorf("the usage of %s names the task %s", task, used.Task)
		}
		out = append(out, task+":"+strconv.FormatInt(used.Calls, 10)+":"+strconv.FormatInt(used.Tokens.Input, 10))
	}
	return strings.Join(out, " ")
}

// continued makes a session that continues the parent after a compression and returns its id
func continued(t *testing.T, st *store, parent string) string {
	t.Helper()
	id := usageSession(t, st, "")
	fencedExec(t, st, `UPDATE sessions SET relation = 'continuation', parent_session_id = ? WHERE id = ?`, parent, id)
	return id
}

// started makes a session the parent started with the relation and returns its id
func started(t *testing.T, st *store, parent, relation string) string {
	t.Helper()
	created, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: "cli", Relation: relation, ParentId: parent})
	if err != nil {
		t.Fatal(err)
	}
	return created.GetId()
}

// UsageByTask sums the helper rows per task over the session and the sessions it continues, the main loop rows never counting. A branch
// and a subagent own their spend, so the walk stops at them and their own rows still sum into their continuations. An unknown and an
// empty id read as an empty map
func TestUsageByTaskSumsTheLineage(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	root := usageSession(t, st, "")
	child := continued(t, st, root)
	grandchild := continued(t, st, child)
	branch := started(t, st, root, sessions.RelationBranch)
	branchChild := continued(t, st, branch)
	subagent := started(t, st, root, sessions.RelationSubagent)
	helperUsage(t, st, root, "vision", auxCall(routeA, 100, 10, 2, 0.5))
	helperUsage(t, st, root, "title_generation", auxCall(routeB, 7, 0, 1, 0.01))
	helperUsage(t, st, child, "vision", auxCall(routeB, 1000, 100, 3, 1.5))
	helperUsage(t, st, grandchild, "compression", auxCall(routeA, 20, 0, 1, 0.2))
	helperUsage(t, st, branch, "vision", auxCall(routeA, 5, 0, 1, 0.05))
	helperUsage(t, st, branchChild, "compression", auxCall(routeA, 3, 0, 1, 0.03))
	helperUsage(t, st, subagent, "title_generation", auxCall(routeA, 9, 0, 1, 0.09))
	for _, id := range []string{root, child, grandchild, branch} {
		queue(t, st, id, usageCall(routeA, 10000, 0, 9, 0))
	}
	flushed(t, st)
	tasks, err := st.UsageByTask(t.Context(), grandchild)
	if err != nil {
		t.Fatal(err)
	}
	vision := tasks["vision"]
	if got := tasksOf(t, st, grandchild); got != "compression:1:20 title_generation:1:7 vision:5:1100" {
		t.Errorf("the tip sums %s", got)
	}
	if vision.Tokens.Output != 110 || !near(vision.Estimated, 2.0) || !near(tasks["compression"].Estimated, 0.2) {
		t.Errorf("the tip's vision sum is %+v", vision)
	}
	for id, want := range map[string]string{root: "title_generation:1:7 vision:2:100", branch: "vision:1:5",
		branchChild: "compression:1:3 vision:1:5", subagent: "title_generation:1:9", "no-such-session": "", "": ""} {
		if got := tasksOf(t, st, id); got != want {
			t.Errorf("%q sums %q, want %q", id, got, want)
		}
	}
}

// A helper call stays off the session counters and the recent route, sums per task whatever its route, counts its billed cost, and makes
// a missing session row with the source unknown and no model. An empty id or task writes nothing, a retired session is refused, and a
// call Validate refuses is invalid_params
func TestAuxiliaryUsageKeepsOffTheSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := usageStore(t)
	id := usageSession(t, st, "")
	queue(t, st, id, usageCall(sessions.BillingRoute{Model: "model-a", HasModel: true, Provider: "prov-a"}, 10, 0, 1, 0))
	flushed(t, st)
	before := accountOf(t, st, id)
	helperUsage(t, st, id, "vision", sessions.AuxiliaryCall{Model: "model-v", Provider: "prov-v", Calls: 2, Estimated: 0.2, Actual: 0.15,
		Tokens: sessions.TokenCounts{Input: 7, Output: 6, CacheRead: 5, CacheWrite: 4, Reasoning: 3}})
	if after := accountOf(t, st, id); after != before {
		t.Errorf("a helper call moved the session from %s to %s", before, after)
	}
	if got := routeOf(t, st, id); !strings.HasPrefix(got, "model-a|") {
		t.Errorf("a helper call moved the recent route to %s", got)
	}
	tasks, err := st.UsageByTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got := tasks["vision"]; got.Tokens != (sessions.TokenCounts{Input: 7, Output: 6, CacheRead: 5, CacheWrite: 4, Reasoning: 3}) ||
		!near(got.Actual, 0.15) || !near(got.Estimated, 0.2) || got.Calls != 2 {
		t.Errorf("the vision sum is %+v", got)
	}

	routeless := usageSession(t, st, "")
	helperUsage(t, st, routeless, "vision", sessions.AuxiliaryCall{Calls: 1, Estimated: 0.7, Tokens: sessions.TokenCounts{Input: 17}})
	helperUsage(t, st, routeless, "vision", auxCall(routeA, 3, 0, 1, 0.3))
	if got := tasksOf(t, st, routeless); got != "vision:2:20" {
		t.Errorf("a call without a route sums %s", got)
	}
	if got := opsRows(t, st, `SELECT model FROM session_model_usage WHERE session_id = ? ORDER BY model`, routeless); !slices.Equal(got,
		[]string{"model-a", "unknown"}) {
		t.Errorf("the helper rows name %q", got)
	}
	if got := accountOf(t, st, routeless); !strings.HasPrefix(got, "0|0|0|0|0|0|") || routeOf(t, st, routeless) != "none" {
		t.Errorf("helper calls moved the session to %s", got)
	}

	for _, empty := range [][2]string{{"no-task-session", ""}, {"", "vision"}} {
		if err := st.AuxiliaryUsage(ctx, empty[0], empty[1], auxCall(routeA, 4, 0, 1, 0)); err != nil {
			t.Errorf("%q answered %v", empty, err)
		}
	}
	if got := sessionRows(t, st, "no-task-session"); got != "0" {
		t.Errorf("a helper call without a task made %s rows", got)
	}

	helperUsage(t, st, "early-session", "title_generation", sessions.AuxiliaryCall{Calls: 1, Tokens: sessions.TokenCounts{Input: 2}, Profile: "work"})
	if got := fencedText(t, st, `SELECT source || '|' || surface || '|' || profile || '|' || COALESCE(model, '-') || '|' || api_call_count
		FROM sessions WHERE id = 'early-session'`); got != "unknown|unknown|work|-|0" {
		t.Errorf("a helper call made the row %s", got)
	}
	if got := tasksOf(t, st, "early-session"); got != "title_generation:1:2" {
		t.Errorf("the early session sums %s", got)
	}

	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at) VALUES ('gone-session', 1)`)
	var retired *fault.Retired
	if err := st.AuxiliaryUsage(ctx, "gone-session", "vision", auxCall(routeA, 1, 0, 1, 0)); !errors.As(err, &retired) {
		t.Errorf("a helper call for a retired session answered %v", err)
	}
	if err := st.AuxiliaryUsage(ctx, id, "vision", sessions.AuxiliaryCall{Calls: -1}); !invalidParams(err) {
		t.Errorf("a call with a negative count answered %v", err)
	}
}

// UsageTotals sums the input and output tokens and, per session, the billed cost before the estimate, over the root sessions with
// enough messages, archived ones only when asked and one profile only when named. Child sessions never count
func TestUsageTotals(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := usageStore(t)
	made := func(profile string, messages int) string {
		created, err := st.Create(ctx, &sessionsv1.Session{Profile: profile, Source: "cli"})
		if err != nil {
			t.Fatal(err)
		}
		fencedExec(t, st, `UPDATE sessions SET message_count = ? WHERE id = ?`, messages, created.GetId())
		return created.GetId()
	}
	billed := 1.0
	withMessage := made("default", 1)
	paid := usageCall(routeA, 10, 5, 1, 9.0)
	paid.Actual = &billed
	queue(t, st, withMessage, paid)
	estimated := made("default", 1)
	queue(t, st, estimated, usageCall(routeA, 20, 5, 1, 0.5))
	queue(t, st, made("default", 0), usageCall(routeA, 100, 0, 1, 0))
	child := made("default", 1)
	fencedExec(t, st, `UPDATE sessions SET parent_session_id = ?, relation = 'continuation' WHERE id = ?`, withMessage, child)
	queue(t, st, child, usageCall(routeA, 1000, 0, 1, 0))
	queue(t, st, made("other", 3), usageCall(routeA, 7, 0, 1, 0.25))
	flushed(t, st)
	total := func(query sessions.UsageTotalsQuery) sessions.UsageTotals {
		t.Helper()
		got, err := st.UsageTotals(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := total(sessions.UsageTotalsQuery{Profile: "default", MinMessages: 1}); got.Tokens != 40 || !near(got.Cost, 1.5) {
		t.Errorf("the default profile totals %+v", got)
	}
	if got := total(sessions.UsageTotalsQuery{Profile: "default"}); got.Tokens != 140 {
		t.Errorf("with no message floor the totals are %+v", got)
	}
	if got := total(sessions.UsageTotalsQuery{MinMessages: 1}); got.Tokens != 47 || !near(got.Cost, 1.75) {
		t.Errorf("every profile totals %+v", got)
	}
	if got := total(sessions.UsageTotalsQuery{Profile: "other", MinMessages: 1}); got.Tokens != 7 {
		t.Errorf("the other profile totals %+v", got)
	}
	fencedExec(t, st, `UPDATE sessions SET archived = 1 WHERE id = ?`, estimated)
	if got := total(sessions.UsageTotalsQuery{Profile: "default", MinMessages: 1}); got.Tokens != 15 {
		t.Errorf("without archived sessions the totals are %+v", got)
	}
	if got := total(sessions.UsageTotalsQuery{Profile: "default", MinMessages: 1, Archived: true}); got.Tokens != 40 {
		t.Errorf("with archived sessions the totals are %+v", got)
	}
	if got := total(sessions.UsageTotalsQuery{Profile: "default", MinMessages: 2, Archived: true}); got.Tokens != 0 || got.Cost != 0 {
		t.Errorf("with a floor no session reaches the totals are %+v", got)
	}
	if _, err := st.UsageTotals(ctx, sessions.UsageTotalsQuery{MinMessages: -1}); !invalidParams(err) {
		t.Errorf("a negative floor answered %v", err)
	}
}

// The prompt cache clock a delta carries is stored as sent, a later clock replaces it and a delta without one keeps it. The newest active
// assistant message stands in for a clock only once the session read or wrote the cache, and the generation counts the rows a compaction
// folded away, never a rewound row. An unknown session has no clock and generation 0
func TestCacheClock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := usageStore(t)
	clock := func(id string) *sessions.CacheClock {
		t.Helper()
		got, err := st.CacheClock(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	generation := func(id string) int64 {
		t.Helper()
		got, err := st.CacheGeneration(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	id := usageSession(t, st, "")
	if got := clock(id); got == nil || *got != (sessions.CacheClock{}) || generation(id) != 0 {
		t.Errorf("a fresh session has the clock %+v", got)
	}
	if got := clock("no-such-session"); got != nil || generation("no-such-session") != 0 {
		t.Errorf("an unknown session has the clock %+v", got)
	}
	const first, second = `{"tier":"5m","sent_at":100.0}`, `{"tier":"1h","sent_at":200.0}`
	parkUsage(t, st)
	stamped := func(text string, input int64) sessions.UsageDelta {
		return sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: input}, Calls: 1, Clock: text}
	}
	queue(t, st, id, stamped(first, 2), stamped(second, 2))
	if got := clock(id); got.Text != second {
		t.Errorf("the clock after two events reads %q", got.Text)
	}
	if got := accountOf(t, st, id); !strings.HasPrefix(got, "4|0|0|0|0|2|") {
		t.Errorf("two clocked deltas read %s", got)
	}
	queue(t, st, id, sessions.UsageDelta{Tokens: sessions.TokenCounts{Output: 5}, Calls: 1})
	if got := clock(id); got.Text != second {
		t.Errorf("a delta without a clock left %q", got.Text)
	}

	resumed := usageSession(t, st, "")
	for i, m := range []struct {
		role   string
		at     float64
		active int
	}{{"user", 100, 1}, {"assistant", 150, 1}, {"assistant", 200, 1}, {"user", 300, 1}, {"assistant", 400, 0}} {
		fencedExec(t, st, `INSERT INTO messages (session_id, role, content, timestamp, message_uid, active) VALUES (?, ?, 'text', ?, ?, ?)`,
			resumed, m.role, m.at, "uid-"+strconv.Itoa(i), m.active)
	}
	queue(t, st, resumed, sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: 10, Output: 4}, Calls: 1})
	if got := clock(resumed); !got.LastAssistant.IsZero() {
		t.Errorf("a session that never used the cache falls back to %v", got.LastAssistant)
	}
	for _, tokens := range []sessions.TokenCounts{{CacheRead: 1}, {CacheWrite: 1}} {
		fencedExec(t, st, `UPDATE sessions SET cache_read_tokens = 0, cache_write_tokens = 0 WHERE id = ?`, resumed)
		queue(t, st, resumed, sessions.UsageDelta{Tokens: tokens, Calls: 1})
		got := clock(resumed)
		if !got.LastAssistant.Equal(time.Unix(200, 0)) || got.Text != "" {
			t.Errorf("after %+v the clock reads %+v", tokens, got)
		}
	}
	if got := generation(resumed); got != 0 {
		t.Errorf("a rewound row moved the generation to %d", got)
	}
	fencedExec(t, st, `UPDATE messages SET active = 0, compacted = 1 WHERE session_id = ? AND active = 1`, resumed)
	if got, read := generation(resumed), clock(resumed).Generation; got != 4 || read != 4 {
		t.Errorf("a compaction of four rows reads the generations %d and %d", got, read)
	}
}

// Adjacent deltas of one session merge where their route, cost fields, source, task and clock agree, in queue order, each merge taking
// the number of its last delta. Deltas of other sessions, and a delta with another route or clock, stand between them unmerged
func TestAdjacentDeltasOfOneSessionMerge(t *testing.T) {
	t.Parallel()
	delta := func(id string, input int64, model, clock string, seq uint64) queuedUsage {
		route := sessions.BillingRoute{Model: model, HasModel: true, Provider: "prov", BaseURL: "https://api.example.test"}
		return queuedUsage{id: id, seq: seq, delta: sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: input, Output: 1}, Calls: 1,
			Route: &route, Source: "cli", Clock: clock}}
	}
	read := func(batch []queuedUsage) string {
		var out []string
		for _, item := range batch {
			out = append(out, item.id+":"+strconv.FormatInt(item.delta.Tokens.Input, 10)+":"+item.delta.Route.Model+":"+item.delta.Clock+":"+
				strconv.FormatUint(item.seq, 10))
		}
		return strings.Join(out, " ")
	}
	for _, c := range []struct {
		name  string
		batch []queuedUsage
		want  string
	}{
		{"routes", []queuedUsage{delta("s", 2, "model-a", "", 2), delta("s", 3, "model-a", "", 3), delta("s", 4, "model-b", "", 4),
			delta("s", 5, "model-a", "", 5)}, "s:5:model-a::3 s:4:model-b::4 s:5:model-a::5"},
		{"clocks", []queuedUsage{delta("s", 2, "model-a", "c1", 1), delta("s", 3, "model-a", "c1", 2), delta("s", 4, "model-a", "c2", 3),
			delta("s", 5, "model-a", "", 4)}, "s:5:model-a:c1:2 s:4:model-a:c2:3 s:5:model-a::4"},
		{"sessions", []queuedUsage{delta("s1", 1, "model-a", "", 1), delta("s2", 1, "model-a", "", 2), delta("s1", 1, "model-a", "", 3)},
			"s1:1:model-a::1 s2:1:model-a::2 s1:1:model-a::3"},
	} {
		if got := read(mergeUsage(c.batch)); got != c.want {
			t.Errorf("%s merge to %s, want %s", c.name, got, c.want)
		}
	}
	billed := 0.5
	plain, paid := delta("s", 1, "model-a", "", 1), delta("s", 1, "model-a", "", 2)
	paid.delta.Actual = &billed
	if merged := mergeUsage([]queuedUsage{plain, plain}); len(merged) != 1 || merged[0].delta.Actual != nil {
		t.Errorf("two deltas without a billed cost merge to %+v", merged)
	}
	if merged := mergeUsage([]queuedUsage{plain, paid}); len(merged) != 1 || merged[0].delta.Actual == nil || *merged[0].delta.Actual != 0.5 {
		t.Errorf("a billed cost after none merges to %+v", merged)
	}
}

// Every field of a usage delta has a merge rule: two deltas with usage that differ in one field alone merge when the field is a token counter, the
// call count or a cost, which the merge adds, and stay apart for every other field, each field of the route among them. A field added to
// the delta or to its route without a rule fails here
func TestEveryDeltaFieldHasAMergeRule(t *testing.T) {
	t.Parallel()
	route := sessions.BillingRoute{Model: "m", HasModel: true, Provider: "p", BaseURL: "u", Mode: "plan"}
	base := sessions.UsageDelta{Calls: 1, Route: &route}
	vary := func(value reflect.Value, name string) {
		switch value.Kind() {
		case reflect.String:
			value.SetString(value.String() + "-other")
		case reflect.Int64:
			value.SetInt(value.Int() + 1)
		case reflect.Float64:
			value.SetFloat(value.Float() + 0.5)
		case reflect.Bool:
			value.SetBool(!value.Bool())
		default:
			t.Fatalf("the field %s has no case in this test", name)
		}
	}
	fields, counters, routes := reflect.TypeFor[sessions.UsageDelta](), reflect.TypeFor[sessions.TokenCounts](), reflect.TypeFor[sessions.BillingRoute]()
	for i := range fields.NumField() {
		name := fields.Field(i).Name
		other := base
		switch name {
		case "Tokens":
			for j := range counters.NumField() {
				next := base
				reflect.ValueOf(&next.Tokens).Elem().Field(j).SetInt(3)
				merged, ok := base.Merge(next)
				if !ok || reflect.ValueOf(merged.Tokens).Field(j).Int() != 3 {
					t.Errorf("deltas that differ in the counter %s alone merge to %+v, %v", counters.Field(j).Name, merged.Tokens, ok)
				}
			}
			continue
		case "Route":
			for j := range routes.NumField() {
				moved := route
				vary(reflect.ValueOf(&moved).Elem().Field(j), "Route."+routes.Field(j).Name)
				next := base
				next.Route = &moved
				if _, ok := base.Merge(next); ok {
					t.Errorf("deltas whose routes differ in %s alone merge", routes.Field(j).Name)
				}
			}
			continue
		case "Actual":
			billed := 0.5
			other.Actual = &billed
		default:
			vary(reflect.ValueOf(&other).Elem().Field(i), name)
		}
		merged, ok := base.Merge(other)
		switch name {
		case "Calls", "Estimated", "Actual":
			if !ok {
				t.Errorf("deltas that differ in %s alone stay apart", name)
			}
		default:
			if ok {
				t.Errorf("deltas that differ in %s alone merge to %+v", name, merged)
			}
		}
	}
}

// The deltas the writer gives back go to the front of the queue in their order, ahead of those queued since, and free the queue. That
// happens on the error a write returns when another write of this process held the writer connection its whole patience
func TestGivenBackDeltasGoFirst(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	q := &st.usage
	q.mu.Lock()
	q.waiting = []queuedUsage{{id: "later", seq: 3}}
	q.busy, q.settled = true, 0
	q.mu.Unlock()
	q.giveBack([]queuedUsage{{id: "first", seq: 1}, {id: "second", seq: 2}})
	q.mu.Lock()
	var order []string
	for _, item := range q.waiting {
		order = append(order, item.id)
	}
	busy, settled := q.busy, q.settled
	q.waiting = nil
	q.mu.Unlock()
	if !slices.Equal(order, []string{"first", "second", "later"}) || busy || settled != 0 {
		t.Errorf("the queue holds %q, busy %v, settled %d", order, busy, settled)
	}
	db, err := st.open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if held := st.heldHere(db, writeSite(nil), time.Second, errWriterBusy); !errors.Is(held, errWriterBusy) {
		t.Errorf("the error of a wait for the writer connection is %v", held)
	}
}

// While the writer waits for a write lock another connection holds, a drain gives up when its time passes and never fails, and once the
// lock goes the delta lands once
func TestDrainGivesUpWhileTheWriterWaits(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := usageStore(t)
	id := usageSession(t, st, "model-a")
	address, err := sqlitex.URI(st.path, "_pragma=busy_timeout(0)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	blocker, err := sql.Open("sqlite", address)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	held, err := blocker.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	queue(t, st, id, usageCall(sessions.BillingRoute{Model: "model-a", HasModel: true, Provider: "prov"}, 1, 1, 1, 0))
	if st.FlushUsage(ctx, 200*time.Millisecond) {
		t.Error("a drain reported true while the writer waited for the lock")
	}
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	flushed(t, st)
	if got := accountOf(t, st, id); !strings.HasPrefix(got, "1|1|0|0|0|1|") {
		t.Errorf("the delta landed as %s", got)
	}
}

// The store's close drains the queue before it closes, and after it a delta applies at once. LetGo drains the queue too, and the next
// delta starts a new writer
func TestStopsDrainTheQueue(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	id := usageSession(t, st, "")
	parkUsage(t, st)
	queue(t, st, id, usageCall(routeA, 3, 0, 1, 0), usageCall(routeA, 4, 0, 1, 0))
	if err := st.LetGo(); err != nil {
		t.Fatal(err)
	}
	if got := accountOf(t, st, id); !strings.HasPrefix(got, "7|0|0|0|0|2|") || waitingUsage(st) != 0 {
		t.Errorf("after LetGo the session reads %s", got)
	}
	queue(t, st, id, usageCall(routeA, 1, 0, 1, 0))
	st.usage.mu.Lock()
	running := st.usage.running
	st.usage.mu.Unlock()
	if !running {
		t.Error("a delta after LetGo started no writer")
	}
	flushed(t, st)
	parkUsage(t, st)
	queue(t, st, id, usageCall(routeA, 10, 0, 1, 0))
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if got := accountOf(t, st, id); !strings.HasPrefix(got, "18|0|0|0|0|4|") {
		t.Errorf("after the close the session reads %s", got)
	}
	queue(t, st, id, usageCall(routeA, 100, 0, 1, 0))
	if got := accountOf(t, st, id); !strings.HasPrefix(got, "118|0|0|0|0|5|") || waitingUsage(st) != 0 {
		t.Errorf("a delta after the close reads %s", got)
	}
}

// The exact readers drain the usage queue before they read or write: Get, the read of one setting, the writes that replace the model or
// the settings, the billing route, the recent route and the cache clock. A lock without a model, the totals, the helper sums and the cache
// generation leave the queue as it is
func TestExactReadersDrainTheQueue(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := usageStore(t)
	id := usageSession(t, st, "model-a")
	model := "model-u"
	parkUsage(t, st)
	for _, c := range []struct {
		name   string
		drains bool
		read   func() error
	}{
		{"Get", true, func() error { _, err := st.Get(ctx, id); return err }},
		{"ConfigValue", true, func() error { _, err := st.ConfigValue(ctx, id, "keep"); return err }},
		{"ReplaceConfig", true, func() error { return st.ReplaceConfig(ctx, id, map[string]any{"keep": 1}, "") }},
		{"SetModel", true, func() error { return st.SetModel(ctx, id, sessions.Route{Model: "model-s"}) }},
		{"SetLock with a model", true, func() error { return st.SetLock(ctx, id, sessions.RuntimeLock{Model: "model-l"}) }},
		{"Update of the model", true, func() error { return st.Update(ctx, id, sessions.Change{Model: &model}) }},
		{"SetBillingRoute", true, func() error { return st.SetBillingRoute(ctx, id, "prov-s", "", nil) }},
		{"RecentRoute", true, func() error { _, err := st.RecentRoute(ctx, id); return err }},
		{"CacheClock", true, func() error { _, err := st.CacheClock(ctx, id); return err }},
		{"SetLock without a model", false, func() error { return st.SetLock(ctx, id, sessions.RuntimeLock{Provider: "vendor"}) }},
		{"UsageTotals", false, func() error { _, err := st.UsageTotals(ctx, sessions.UsageTotalsQuery{}); return err }},
		{"UsageByTask", false, func() error { _, err := st.UsageByTask(ctx, id); return err }},
		{"CacheGeneration", false, func() error { _, err := st.CacheGeneration(ctx, id); return err }},
	} {
		queue(t, st, id, usageCall(routeA, 1, 0, 1, 0))
		if err := c.read(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if left := waitingUsage(st); (left == 0) != c.drains {
			t.Errorf("%s left %d deltas queued", c.name, left)
		}
		flushed(t, st)
	}
}
