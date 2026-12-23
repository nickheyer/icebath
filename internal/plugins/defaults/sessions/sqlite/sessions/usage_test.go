package sessions

import (
	"database/sql"
	"errors"
	"maps"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Standard test billing routes.
var (
	routeA = sessions.BillingRoute{Model: "model-a", HasModel: true, Provider: "prov-a", BaseURL: "https://a.example", Mode: "plan"}
	routeB = sessions.BillingRoute{Model: "model-b", HasModel: true, Provider: "prov-b", BaseURL: "https://b.example", Mode: "included"}
)

// usageStore opens a test store and registers stopUsage cleanup before the temp dir is removed.
func usageStore(t *testing.T) *store {
	t.Helper()
	st, _ := openTestStore(t, t.TempDir())
	t.Cleanup(func() { st.stopUsage(true) })
	return st
}

// usageSession creates a cli session in the default profile with optional model.
func usageSession(t *testing.T, st *store, model string) string {
	t.Helper()
	created, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: "cli", Model: model})
	if err != nil {
		t.Fatal(err)
	}
	return created.GetId()
}

// usageCall builds a main-loop UsageDelta for route.
func usageCall(route sessions.BillingRoute, input, output, calls int64, estimated float64) sessions.UsageDelta {
	return sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: input, Output: output}, Calls: calls, Estimated: estimated, Route: &route}
}

// queue enqueues deltas in order for session id.
func queue(t *testing.T, st *store, id string, deltas ...sessions.UsageDelta) {
	t.Helper()
	for _, delta := range deltas {
		if err := st.QueueUsage(t.Context(), id, delta); err != nil {
			t.Fatal(err)
		}
	}
}

// flushed drains the usage queue and fails if it times out.
func flushed(t *testing.T, st *store) {
	t.Helper()
	if !st.FlushUsage(t.Context(), time.Minute) {
		t.Fatal("usage queue did not drain")
	}
}

// parkUsage stops any active usage writer and holds stopping=true so queued deltas accumulate until FlushUsage.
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

// waitingUsage returns the number of deltas currently buffered in usageQueue.
func waitingUsage(st *store) int {
	st.usage.mu.Lock()
	defer st.usage.mu.Unlock()
	return len(st.usage.waiting)
}

// accountOf formats the session row's token counters, micro-USD costs, cost metadata, model, and billing route separated by '|'.
func accountOf(t *testing.T, st *store, id string) string {
	t.Helper()
	return fencedText(t, st, `SELECT input_tokens || '|' || output_tokens || '|' || cache_read_tokens || '|' || cache_write_tokens || '|' ||
		reasoning_tokens || '|' || api_call_count || '|' || COALESCE(CAST(ROUND(estimated_cost_usd * 1000000) AS INTEGER), '-') || '|' ||
		COALESCE(CAST(ROUND(actual_cost_usd * 1000000) AS INTEGER), '-') || '|' || COALESCE(cost_status, '-') || '|' ||
		COALESCE(cost_source, '-') || '|' || COALESCE(pricing_version, '-') || '|' || COALESCE(model, '-') || '|' ||
		COALESCE(billing_provider, '-') || '|' || COALESCE(billing_base_url, '-') || '|' || COALESCE(billing_mode, '-')
		FROM sessions WHERE id = ?`, id)
}

// routeOf formats RecentRoute for id as model|provider|base_url|mode|calls, or "none".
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
		t.Errorf("recent route for %s missing HasModel", id)
	}
	return strings.Join([]string{r.Model, r.Provider, r.BaseURL, r.Mode, strconv.FormatInt(recent.Calls, 10)}, "|")
}

// sessionRows returns the row count for session id.
func sessionRows(t *testing.T, st *store, id string) string {
	t.Helper()
	return fencedText(t, st, `SELECT COUNT(*) FROM sessions WHERE id = ?`, id)
}

// near compares two float64 costs within 1e-6.
func near(a, b float64) bool {
	return math.Abs(a-b) < 1e-6
}

// QueueUsage rejects empty session ids and invalid deltas before enqueueing.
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
			t.Errorf("QueueUsage(%q, %+v) = %v, want invalid_params", bad.id, bad.delta, err)
		}
	}
	st.usage.mu.Lock()
	queued := st.usage.queued
	st.usage.mu.Unlock()
	if queued != 0 || waitingUsage(st) != 0 {
		t.Errorf("queued %d deltas after refusals", queued)
	}
	if got := accountOf(t, st, id); got != "0|0|0|0|0|0|-|-|-|-|-|-|-|-|-" {
		t.Errorf("session modified after refusals: %s", got)
	}
}

// Usage deltas update all session token, cost, call, metadata, and attribution columns accurately.
func TestOneDeltaLandsEveryField(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	id := usageSession(t, st, "")
	actual := 0.4
	queue(t, st, id, sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: 10, Output: 5, CacheRead: 2, CacheWrite: 1, Reasoning: 3},
		Calls: 1, Estimated: 0.5, Actual: &actual, CostStatus: "final", CostSource: "api", PricingVersion: "pv-2026-01", Route: &routeA})
	flushed(t, st)
	if got := accountOf(t, st, id); got != "10|5|2|1|3|1|500000|400000|final|api|pv-2026-01|model-a|prov-a|https://a.example|plan" {
		t.Errorf("single delta = %s", got)
	}
	if got := routeOf(t, st, id); got != "model-a|prov-a|https://a.example|plan|1" {
		t.Errorf("recent route = %s", got)
	}
	other := usageSession(t, st, "")
	for range 3 {
		queue(t, st, other, usageCall(routeA, 10, 4, 1, 0.25))
	}
	flushed(t, st)
	if got := accountOf(t, st, other); !strings.HasPrefix(got, "30|12|0|0|0|3|750000|-|") {
		t.Errorf("three deltas = %s", got)
	}
	if got := routeOf(t, st, other); got != "model-a|prov-a|https://a.example|plan|3" {
		t.Errorf("recent route after three deltas = %s", got)
	}
}

// Actual-cost-only deltas update session actual_cost_usd without adding attribution rows.
func TestCostOnlyDeltaLandsOnTheSession(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	id := usageSession(t, st, "")
	billed := 0.9
	queue(t, st, id, sessions.UsageDelta{Actual: &billed, Route: &routeA})
	flushed(t, st)
	if got := accountOf(t, st, id); got != "0|0|0|0|0|0|0|900000|-|-|-|model-a|prov-a|https://a.example|plan" {
		t.Errorf("cost-only delta = %s", got)
	}
	if got := routeOf(t, st, id); got != "none" {
		t.Errorf("cost-only delta created recent route %s", got)
	}
}

// Batched queued deltas produce the same session and attribution state as flushing each delta individually.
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
		t.Errorf("batched %s != sequential %s", one, other)
	}
	if one != "210|21|0|0|0|7|1000000|550000|final|api|pv-1|model-a|prov-a|https://a.example|plan" {
		t.Errorf("deltas = %s", one)
	}
	if a, b := routeOf(t, st, batched), routeOf(t, st, sequential); a != b || a != "model-a|prov-a|https://a.example|plan|5" {
		t.Errorf("recent routes = %s, %s", a, b)
	}
}

// Merging never combines deltas where HasUsage differs or where canceling estimates would change attribution presence.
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
		{"actual cost only then tokens", []sessions.UsageDelta{{Actual: &billed, Route: &routeA}, usageCall(routeA, 10, 0, 1, 0)},
			"model-a|prov-a|1|10|0|0"},
		{"canceling estimates", []sessions.UsageDelta{usageCall(routeA, 0, 0, 0, 0.5), usageCall(routeA, 0, 0, 0, -0.5)},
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
			t.Errorf("%s: batched %s != sequential %s", c.name, one, other)
		}
		if one, other := rows(batched), rows(sequential); one != other || one != c.want {
			t.Errorf("%s: batched attribution %q != sequential %q, want %q", c.name, one, other, c.want)
		}
	}
}

// Queue order determines the recent route across interleaved sessions.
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
		t.Errorf("ab recent route = %s", got)
	}
	if got := routeOf(t, st, ba); !strings.HasPrefix(got, "model-a|") {
		t.Errorf("ba recent route = %s", got)
	}
	if got := accountOf(t, st, first); !strings.HasPrefix(got, "5|0|0|0|0|2|") {
		t.Errorf("first session = %s", got)
	}
	if got := accountOf(t, st, second); !strings.HasPrefix(got, "10|0|0|0|0|2|") {
		t.Errorf("second session = %s", got)
	}
	if a, b := routeOf(t, st, first), routeOf(t, st, second); !strings.HasPrefix(a, "model-b|") || !strings.HasPrefix(b, "model-a|") {
		t.Errorf("interleaved recent routes = %s, %s", a, b)
	}
}

// FlushUsage on an empty queue immediately returns true without modifying rows.
func TestEmptyDrainReportsTrue(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	id := usageSession(t, st, "")
	if !st.FlushUsage(t.Context(), sessions.UsageFlushWait) || !st.FlushUsage(t.Context(), 0) {
		t.Fatal("FlushUsage on empty queue returned false")
	}
	if got := accountOf(t, st, id); got != "0|0|0|0|0|0|-|-|-|-|-|-|-|-|-" {
		t.Errorf("empty drain modified session: %s", got)
	}
	if got := routeOf(t, st, id); got != "none" {
		t.Errorf("fresh session recent route = %s", got)
	}
}

// Concurrent callers queuing usage deltas into the same session preserve exact sums and per-route call counts.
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
		t.Fatalf("FlushUsage results = %v", drained)
	}
	if got := accountOf(t, st, two); !strings.HasPrefix(got, "50|50|0|0|0|50|500000|") {
		t.Errorf("concurrent two-caller session = %s", got)
	}
	if got := routeOf(t, st, two); !strings.HasSuffix(got, "|25") {
		t.Errorf("concurrent two-caller recent route = %s", got)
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
		t.Errorf("storm session = %s, want prefix %s", got, want)
	}
	if got := routeOf(t, st, storm); got != "model-storm|prov-storm|||"+strconv.Itoa(calls) {
		t.Errorf("storm recent route = %s", got)
	}
}

// RecentRoute selects the latest-used route (breaking ties by rowid) rather than the highest call count, and separates base URLs.
func TestRecentRouteIsTheLastUsedRoute(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	id := usageSession(t, st, "")
	a := sessions.BillingRoute{Model: "model-a", HasModel: true, Provider: "prov-a"}
	b := sessions.BillingRoute{Model: "model-b", HasModel: true, Provider: "prov-b"}
	queue(t, st, id, usageCall(a, 10, 0, 5, 0), usageCall(b, 1, 0, 2, 0))
	if got := routeOf(t, st, id); got != "model-b|prov-b|||2" {
		t.Errorf("last-used route = %s", got)
	}
	queue(t, st, id, usageCall(a, 1, 0, 1, 0))
	if got := routeOf(t, st, id); got != "model-a|prov-a|||6" {
		t.Errorf("re-used route = %s", got)
	}

	urls := usageSession(t, st, "")
	for _, c := range []struct {
		url   string
		calls int64
	}{{"https://u1", 2}, {"https://u2", 5}} {
		queue(t, st, urls, usageCall(sessions.BillingRoute{Model: "model-a", HasModel: true, Provider: "prov-a", BaseURL: c.url}, 1, 0, c.calls, 0))
	}
	if got := routeOf(t, st, urls); got != "model-a|prov-a|https://u2||5" {
		t.Errorf("multi-URL recent route = %s", got)
	}

	tie := usageSession(t, st, "")
	for _, model := range []string{"a", "b", "a"} {
		queue(t, st, tie, sessions.UsageDelta{Calls: 1, Route: &sessions.BillingRoute{Model: model, HasModel: true, Provider: "p"}})
	}
	flushed(t, st)
	fencedExec(t, st, `UPDATE session_model_usage SET last_seen = 1700000000 WHERE session_id = ?`, tie)
	if got := routeOf(t, st, tie); got != "b|p|||1" {
		t.Errorf("tied recent route = %s", got)
	}
	if got := routeOf(t, st, "no-such-session"); got != "none" {
		t.Errorf("unknown session recent route = %s", got)
	}
}

// Async delta write failures (such as retired sessions) are logged and dropped without blocking subsequent deltas; inline writes after
// Close return errors directly.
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
		t.Errorf("dropped delta log = %q", lines.String())
	}
	if got := sessionRows(t, st, "gone-session"); got != "0" {
		t.Errorf("retired session row count = %s", got)
	}
	if got := accountOf(t, st, alive); !strings.HasPrefix(got, "3|0|") {
		t.Errorf("subsequent delta = %s", got)
	}
	st.stopUsage(true)
	var retired *fault.Retired
	if err := st.QueueUsage(t.Context(), "gone-session", usageCall(routeA, 2, 0, 1, 0)); !errors.As(err, &retired) {
		t.Errorf("post-close retired QueueUsage err = %v", err)
	}
}

// guardUsage runs before applyUsage so accounting failures preserve the guarded row and route model while dropping failed counters.
func TestAccountingFailureKeepsTheGuardRow(t *testing.T) {
	t.Parallel()
	lines := logLines(t, "s-guarded")
	st := usageStore(t)
	queue(t, st, "s-guarded", sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: 1}, Calls: 1})
	flushed(t, st)
	if got := accountOf(t, st, "s-guarded"); got != "1|0|0|0|0|1|0|-|-|-|-|-|-|-|-" {
		t.Fatalf("first delta = %s", got)
	}
	fencedExec(t, st, `CREATE TRIGGER usage_attribution_refused BEFORE INSERT ON session_model_usage
		BEGIN SELECT RAISE(ABORT, 'attribution refused for test'); END`)
	queue(t, st, "s-guarded", sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: 7}, Calls: 2,
		Route: &sessions.BillingRoute{Model: "new", HasModel: true, Provider: "provider"}})
	flushed(t, st)
	if !strings.Contains(lines.String(), `"session":"s-guarded"`) {
		t.Errorf("failed accounting log = %q", lines.String())
	}
	if got := accountOf(t, st, "s-guarded"); got != "1|0|0|0|0|1|0|-|-|-|-|new|-|-|-" {
		t.Errorf("session after failed accounting = %s", got)
	}
	if got := fencedText(t, st, `SELECT COUNT(*) || '|' || SUM(api_call_count) || '|' || MIN(model) FROM session_model_usage
		WHERE session_id = 's-guarded'`); got != "1|1|unknown" {
		t.Errorf("attribution rows = %s, want 1|1|unknown", got)
	}
	fencedExec(t, st, `DROP TRIGGER usage_attribution_refused`)
	queue(t, st, "s-guarded", sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: 7}, Calls: 2})
	flushed(t, st)
	if got := accountOf(t, st, "s-guarded"); !strings.HasPrefix(got, "8|0|0|0|0|3|") {
		t.Errorf("delta after recovery = %s", got)
	}
}

// Missing session rows created by usage deltas record delta source/profile or "unknown", which later real sources replace.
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
		t.Errorf("sourced missing row = %s", got)
	}
	if got := read("ghost"); got != "unknown|unknown|default|"+self+"|ghost|1" {
		t.Errorf("unsourced missing row = %s", got)
	}
	sourced := usageCall(routeA, 1, 0, 1, 0)
	sourced.Source = "cli"
	queue(t, st, "ghost", sourced)
	flushed(t, st)
	if got := read("ghost"); got != "cli|cli|default|"+self+"|ghost|2" {
		t.Errorf("row after real source = %s", got)
	}

	owned := usageSession(t, st, "")
	sourced.Source = "telegram"
	queue(t, st, owned, sourced)
	flushed(t, st)
	if got := read(owned); !strings.HasPrefix(got, "cli|cli|default|") {
		t.Errorf("existing source overwritten: %s", got)
	}

	parkUsage(t, st)
	first, second := usageCall(routeA, 1, 0, 1, 0), usageCall(routeA, 2, 0, 1, 0)
	first.Source, second.Source = "cli", "cli"
	queue(t, st, "merged-ghost", first, second)
	flushed(t, st)
	if got := read("merged-ghost"); got != "cli|cli|default|"+self+"|merged-ghost|2" {
		t.Errorf("merged missing row = %s", got)
	}

	empty := usageSession(t, st, "")
	queue(t, st, empty, sessions.UsageDelta{Route: &sessions.BillingRoute{HasModel: true, Provider: "prov", BaseURL: "https://api.example.test",
		Mode: "chat"}})
	flushed(t, st)
	if got := accountOf(t, st, empty); got != "0|0|0|0|0|0|0|-|-|-|-||-|-|-" {
		t.Errorf("non-accounting empty-model delta = %s", got)
	}
}

// Provider-only routes fill unset billing fields without touching model; empty models (HasModel=true, Model="") set "" when unset.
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
		{"provider on bare session", "", false, call(providerOnly), "-|prov|https://api.example.test|chat|1|10", "none"},
		{"provider on modeled session", "m0", false, call(providerOnly), "m0|prov|https://api.example.test|chat|1|10",
			"m0|prov|https://api.example.test|chat|1"},
		{"provider with stored route", "m0", true, call(providerOnly), "m0|stored|https://stored.test|chat|1|10",
			"m0|prov|https://api.example.test|chat|1"},
		{"non-accounting provider", "", false, sessions.UsageDelta{Route: &providerOnly}, "-|-|-|-|0|0", "none"},
		{"empty model on bare session", "", false, call(emptyModel), "|prov|https://api.example.test|chat|1|10", "none"},
		{"empty model on modeled session", "m0", false, call(emptyModel), "m0|prov|https://api.example.test|chat|1|10",
			"m0|prov|https://api.example.test|chat|1"},
		{"non-accounting empty model", "", false, sessions.UsageDelta{Route: &emptyModel}, "|-|-|-|0|0", "none"},
		{"empty model only", "", false, usageCall(sessions.BillingRoute{HasModel: true}, 1, 0, 1, 0), "|-|-|-|1|1", "none"},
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
			t.Errorf("%s: session = %s, want %s", c.name, got, c.billing)
		}
		if got := routeOf(t, st, id); got != c.recent {
			t.Errorf("%s: recent route = %s, want %s", c.name, got, c.recent)
		}
	}
}

// Accounted deltas update session model on first call, while non-accounting deltas only fill NULL model columns.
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
			{"call", sessions.UsageDelta{Calls: 1, Route: &route}, true},
			{"estimate", sessions.UsageDelta{Estimated: 0.5, Route: &route}, true},
			{"actual cost", sessions.UsageDelta{Actual: &half, Route: &route}, true},
			{"tokens without route", sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: 2}}, true},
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
				t.Errorf("%s (%s): got %s, want %s", c.name, initial, got, want+"|"+source)
			}
		}
	}
}

// Zero-call accounted deltas continue updating session model and provider until api_call_count > 0.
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
				t.Errorf("initial=%s step=%s/%d: got %s", initial, step.model, step.calls, got)
			}
		}
	}
}

// When the first accounted delta matches the session's model and provider, existing base URL and mode remain intact.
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
		t.Errorf("session = %s", got)
	}
}

// When the first accounted delta differs in model or provider, it replaces the entire billing route including clearing empty fields.
func TestFirstAccountedRouteReplacesEveryRouteField(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	apiKey := "api_key"
	for _, c := range []struct {
		name  string
		route sessions.BillingRoute
		want  string
	}{
		{"fallback provider", sessions.BillingRoute{Model: "fallback", HasModel: true, Provider: "fallback-provider"},
			"fallback|fallback-provider|-|-"},
		{"different model on same route", sessions.BillingRoute{Model: "other", HasModel: true, Provider: "primary-provider",
			BaseURL: "https://primary.example/v1"}, "other|primary-provider|https://primary.example/v1|-"},
	} {
		id := usageSession(t, st, "primary")
		if err := st.SetBillingRoute(t.Context(), id, "primary-provider", "https://primary.example/v1", &apiKey); err != nil {
			t.Fatal(err)
		}
		queue(t, st, id, sessions.UsageDelta{Calls: 1, Route: &c.route})
		flushed(t, st)
		if got := accountOf(t, st, id); !strings.HasSuffix(got, "|"+c.want) {
			t.Errorf("%s: session = %s, want suffix %s", c.name, got, c.want)
		}
	}
}

// Non-zero estimates record attribution rows with 0 calls, while actual costs only update session actual_cost_usd.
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
		{"estimate", 0.5, nil, "m|p|url|api|0", "500000|-|0|0"},
		{"negative estimate", -0.5, nil, "m|p|url|api|0", "-500000|-|0|0"},
		{"zero estimate", 0, nil, "none", "0|-|0|0"},
		{"actual cost", 0, &half, "none", "0|500000|0|0"},
		{"zero actual cost", 0, &zero, "none", "0|0|0|0"},
	} {
		id := usageSession(t, st, "")
		queue(t, st, id, sessions.UsageDelta{Estimated: c.estimated, Actual: c.actual, Route: &route})
		flushed(t, st)
		if got := routeOf(t, st, id); got != c.recent {
			t.Errorf("%s: recent route = %s, want %s", c.name, got, c.recent)
		}
		if got := costs(id); got != c.costs {
			t.Errorf("%s: costs = %s, want %s", c.name, got, c.costs)
		}
	}
	fresh := usageSession(t, st, "")
	for i, step := range []struct {
		delta sessions.UsageDelta
		want  string
	}{{sessions.UsageDelta{}, "0|-|0|0"}, {sessions.UsageDelta{Estimated: 0.25}, "250000|-|0|0"}, {sessions.UsageDelta{}, "250000|-|0|0"}} {
		if i == 0 {
			if got := costs(fresh); got != "-|-|0|0" {
				t.Errorf("fresh session costs = %s", got)
			}
		}
		queue(t, st, fresh, step.delta)
		flushed(t, st)
		if got := costs(fresh); got != step.want {
			t.Errorf("step %d costs = %s, want %s", i, got, step.want)
		}
	}
}

// Task-scoped deltas update session counters and unset route fields, record per-task attribution, and do not become RecentRoute.
func TestTaskDeltaCountsButNeverBecomesTheRecentRoute(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	id := usageSession(t, st, "")
	voice := usageCall(routeB, 7, 0, 2, 0)
	voice.Task = "voice_chat"
	queue(t, st, id, voice, usageCall(routeA, 1, 0, 1, 0))
	flushed(t, st)
	if got := accountOf(t, st, id); got != "8|0|0|0|0|3|0|-|-|-|-|model-b|prov-b|https://b.example|included" {
		t.Errorf("session = %s", got)
	}
	if got := routeOf(t, st, id); got != "model-a|prov-a|https://a.example|plan|1" {
		t.Errorf("recent route = %s", got)
	}
	tasks, err := st.UsageByTask(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got := tasks["voice_chat"]; len(tasks) != 1 || got.Calls != 2 || got.Tokens.Input != 7 || got.Task != "voice_chat" {
		t.Errorf("tasks = %+v", tasks)
	}
}

// SetBillingRoute flushes queued usage, updates billing provider/URL (and optional mode), and yields only to the first accounted delta.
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
		t.Errorf("session after SetBillingRoute = %s", got)
	}
	kept := fencedText(t, st, `SELECT model_config || '|' || system_prompt_hash FROM sessions WHERE id = ?`, id)
	if kept != `{"provider":"prov-a","yolo_mode":true}|stored-hash` {
		t.Errorf("model_config or system_prompt_hash modified: %s", kept)
	}
	if got := routeOf(t, st, id); got != "model-a|prov-a|https://a.example|plan|1" {
		t.Errorf("recent route changed to %s", got)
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
			t.Errorf("route = %s, want %s", got, step.want)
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
		t.Errorf("later deltas overwrote set route: %s", got)
	}
	if got := routeOf(t, st, sticky); !strings.HasPrefix(got, "model-a|") {
		t.Errorf("recent route after SetBillingRoute = %s", got)
	}

	early := usageSession(t, st, "")
	if err := st.SetBillingRoute(ctx, early, "prov-set", "https://set.example", &plan); err != nil {
		t.Fatal(err)
	}
	none := 0.0
	queue(t, st, early, sessions.UsageDelta{Actual: &none, Route: &routeB})
	flushed(t, st)
	if got := route(early); got != "prov-set|https://set.example|plan" {
		t.Errorf("non-accounting delta overwrote early route: %s", got)
	}
	queue(t, st, early, usageCall(routeB, 10, 5, 1, 0.01))
	flushed(t, st)
	if got := route(early); got != "prov-b|https://b.example|included" {
		t.Errorf("first accounted delta did not update early route: %s", got)
	}

	if err := st.SetBillingRoute(ctx, "no-such-session", "p", "u", &plan); err != nil {
		t.Errorf("missing session SetBillingRoute returned %v", err)
	}
	if got := sessionRows(t, st, "no-such-session"); got != "0" {
		t.Errorf("missing session SetBillingRoute created %s rows", got)
	}
}

// auxCall creates an AuxiliaryCall for route.
func auxCall(route sessions.BillingRoute, input, output, calls int64, estimated float64) sessions.AuxiliaryCall {
	return sessions.AuxiliaryCall{Model: route.Model, Provider: route.Provider, BaseURL: route.BaseURL, Calls: calls, Estimated: estimated,
		Tokens: sessions.TokenCounts{Input: input, Output: output}}
}

// helperUsage records an AuxiliaryUsage call and fails on error.
func helperUsage(t *testing.T, st *store, id, task string, call sessions.AuxiliaryCall) {
	t.Helper()
	if err := st.AuxiliaryUsage(t.Context(), id, task, call); err != nil {
		t.Fatal(err)
	}
}

// tasksOf formats UsageByTask as sorted task:calls:input_tokens entries.
func tasksOf(t *testing.T, st *store, id string) string {
	t.Helper()
	tasks, err := st.UsageByTask(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if tasks == nil {
		t.Fatalf("UsageByTask(%q) = nil", id)
	}
	var out []string
	for _, task := range slices.Sorted(maps.Keys(tasks)) {
		used := tasks[task]
		if used.Task != task {
			t.Errorf("task key %s != Task field %s", task, used.Task)
		}
		out = append(out, task+":"+strconv.FormatInt(used.Calls, 10)+":"+strconv.FormatInt(used.Tokens.Input, 10))
	}
	return strings.Join(out, " ")
}

// continued creates a continuation session from parent.
func continued(t *testing.T, st *store, parent string) string {
	t.Helper()
	id := usageSession(t, st, "")
	fencedExec(t, st, `UPDATE sessions SET relation = 'continuation', parent_session_id = ? WHERE id = ?`, parent, id)
	return id
}

// started creates a child session of parent with relation.
func started(t *testing.T, st *store, parent, relation string) string {
	t.Helper()
	created, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: "cli", Relation: relation, ParentId: parent})
	if err != nil {
		t.Fatal(err)
	}
	return created.GetId()
}

// UsageByTask aggregates auxiliary task usage across continuation lineages while isolating branches and subagents.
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
		t.Errorf("grandchild tasks = %s", got)
	}
	if vision.Tokens.Output != 110 || !near(vision.Estimated, 2.0) || !near(tasks["compression"].Estimated, 0.2) {
		t.Errorf("grandchild vision task = %+v", vision)
	}
	for id, want := range map[string]string{root: "title_generation:1:7 vision:2:100", branch: "vision:1:5",
		branchChild: "compression:1:3 vision:1:5", subagent: "title_generation:1:9", "no-such-session": "", "": ""} {
		if got := tasksOf(t, st, id); got != want {
			t.Errorf("%q tasks = %q, want %q", id, got, want)
		}
	}
}

// AuxiliaryUsage records task usage without altering session counters or RecentRoute, creates missing rows as unknown, and validates
// inputs and retired ids.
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
		t.Errorf("AuxiliaryUsage altered session from %s to %s", before, after)
	}
	if got := routeOf(t, st, id); !strings.HasPrefix(got, "model-a|") {
		t.Errorf("AuxiliaryUsage altered recent route to %s", got)
	}
	tasks, err := st.UsageByTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got := tasks["vision"]; got.Tokens != (sessions.TokenCounts{Input: 7, Output: 6, CacheRead: 5, CacheWrite: 4, Reasoning: 3}) ||
		!near(got.Actual, 0.15) || !near(got.Estimated, 0.2) || got.Calls != 2 {
		t.Errorf("vision task = %+v", got)
	}

	routeless := usageSession(t, st, "")
	helperUsage(t, st, routeless, "vision", sessions.AuxiliaryCall{Calls: 1, Estimated: 0.7, Tokens: sessions.TokenCounts{Input: 17}})
	helperUsage(t, st, routeless, "vision", auxCall(routeA, 3, 0, 1, 0.3))
	if got := tasksOf(t, st, routeless); got != "vision:2:20" {
		t.Errorf("routeless tasks = %s", got)
	}
	if got := opsRows(t, st, `SELECT model FROM session_model_usage WHERE session_id = ? ORDER BY model`, routeless); !slices.Equal(got,
		[]string{"model-a", "unknown"}) {
		t.Errorf("attribution models = %q", got)
	}
	if got := accountOf(t, st, routeless); !strings.HasPrefix(got, "0|0|0|0|0|0|") || routeOf(t, st, routeless) != "none" {
		t.Errorf("AuxiliaryUsage altered routeless session: %s", got)
	}

	for _, empty := range [][2]string{{"no-task-session", ""}, {"", "vision"}} {
		if err := st.AuxiliaryUsage(ctx, empty[0], empty[1], auxCall(routeA, 4, 0, 1, 0)); err != nil {
			t.Errorf("empty arg %q returned %v", empty, err)
		}
	}
	if got := sessionRows(t, st, "no-task-session"); got != "0" {
		t.Errorf("empty task created %s rows", got)
	}

	helperUsage(t, st, "early-session", "title_generation", sessions.AuxiliaryCall{Calls: 1, Tokens: sessions.TokenCounts{Input: 2}, Profile: "work"})
	if got := fencedText(t, st, `SELECT source || '|' || surface || '|' || profile || '|' || COALESCE(model, '-') || '|' || api_call_count
		FROM sessions WHERE id = 'early-session'`); got != "unknown|unknown|work|-|0" {
		t.Errorf("early session row = %s", got)
	}
	if got := tasksOf(t, st, "early-session"); got != "title_generation:1:2" {
		t.Errorf("early session tasks = %s", got)
	}

	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at) VALUES ('gone-session', 1)`)
	var retired *fault.Retired
	if err := st.AuxiliaryUsage(ctx, "gone-session", "vision", auxCall(routeA, 1, 0, 1, 0)); !errors.As(err, &retired) {
		t.Errorf("retired AuxiliaryUsage returned %v", err)
	}
	if err := st.AuxiliaryUsage(ctx, id, "vision", sessions.AuxiliaryCall{Calls: -1}); !invalidParams(err) {
		t.Errorf("negative-call AuxiliaryUsage returned %v", err)
	}
}

// UsageTotals sums root session tokens and costs (preferring actual over estimated), filtering by MinMessages, Archived, and Profile.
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
		t.Errorf("default profile totals = %+v", got)
	}
	if got := total(sessions.UsageTotalsQuery{Profile: "default"}); got.Tokens != 140 {
		t.Errorf("no-floor totals = %+v", got)
	}
	if got := total(sessions.UsageTotalsQuery{MinMessages: 1}); got.Tokens != 47 || !near(got.Cost, 1.75) {
		t.Errorf("all-profile totals = %+v", got)
	}
	if got := total(sessions.UsageTotalsQuery{Profile: "other", MinMessages: 1}); got.Tokens != 7 {
		t.Errorf("other profile totals = %+v", got)
	}
	fencedExec(t, st, `UPDATE sessions SET archived = 1 WHERE id = ?`, estimated)
	if got := total(sessions.UsageTotalsQuery{Profile: "default", MinMessages: 1}); got.Tokens != 15 {
		t.Errorf("unarchived totals = %+v", got)
	}
	if got := total(sessions.UsageTotalsQuery{Profile: "default", MinMessages: 1, Archived: true}); got.Tokens != 40 {
		t.Errorf("including archived totals = %+v", got)
	}
	if got := total(sessions.UsageTotalsQuery{Profile: "default", MinMessages: 2, Archived: true}); got.Tokens != 0 || got.Cost != 0 {
		t.Errorf("unmatched floor totals = %+v", got)
	}
	if _, err := st.UsageTotals(ctx, sessions.UsageTotalsQuery{MinMessages: -1}); !invalidParams(err) {
		t.Errorf("negative MinMessages returned %v", err)
	}
}

// CacheClock stores and preserves prompt cache clocks, falls back to the latest active assistant message when cached tokens exist, and
// counts compacted rows as CacheGeneration.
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
		t.Errorf("fresh session clock = %+v", got)
	}
	if got := clock("no-such-session"); got != nil || generation("no-such-session") != 0 {
		t.Errorf("missing session clock = %+v", got)
	}
	const first, second = `{"tier":"5m","sent_at":100.0}`, `{"tier":"1h","sent_at":200.0}`
	parkUsage(t, st)
	stamped := func(text string, input int64) sessions.UsageDelta {
		return sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: input}, Calls: 1, Clock: text}
	}
	queue(t, st, id, stamped(first, 2), stamped(second, 2))
	if got := clock(id); got.Text != second {
		t.Errorf("clock text = %q, want %q", got.Text, second)
	}
	if got := accountOf(t, st, id); !strings.HasPrefix(got, "4|0|0|0|0|2|") {
		t.Errorf("clocked deltas = %s", got)
	}
	queue(t, st, id, sessions.UsageDelta{Tokens: sessions.TokenCounts{Output: 5}, Calls: 1})
	if got := clock(id); got.Text != second {
		t.Errorf("delta without clock altered Text to %q", got.Text)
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
		t.Errorf("uncached session fell back to %v", got.LastAssistant)
	}
	for _, tokens := range []sessions.TokenCounts{{CacheRead: 1}, {CacheWrite: 1}} {
		fencedExec(t, st, `UPDATE sessions SET cache_read_tokens = 0, cache_write_tokens = 0 WHERE id = ?`, resumed)
		queue(t, st, resumed, sessions.UsageDelta{Tokens: tokens, Calls: 1})
		got := clock(resumed)
		if !got.LastAssistant.Equal(time.Unix(200, 0)) || got.Text != "" {
			t.Errorf("after %+v: clock = %+v", tokens, got)
		}
	}
	if got := generation(resumed); got != 0 {
		t.Errorf("inactive non-compacted row raised generation to %d", got)
	}
	fencedExec(t, st, `UPDATE messages SET active = 0, compacted = 1 WHERE session_id = ? AND active = 1`, resumed)
	if got, read := generation(resumed), clock(resumed).Generation; got != 4 || read != 4 {
		t.Errorf("compacted generation = %d, %d; want 4", got, read)
	}
}

// Adjacent compatible deltas for the same session coalesce in queue order, taking the latest seq.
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
			t.Errorf("%s merged to %s, want %s", c.name, got, c.want)
		}
	}
	billed := 0.5
	plain, paid := delta("s", 1, "model-a", "", 1), delta("s", 1, "model-a", "", 2)
	paid.delta.Actual = &billed
	if merged := mergeUsage([]queuedUsage{plain, plain}); len(merged) != 1 || merged[0].delta.Actual != nil {
		t.Errorf("two unpaid deltas merged to %+v", merged)
	}
	if merged := mergeUsage([]queuedUsage{plain, paid}); len(merged) != 1 || merged[0].delta.Actual == nil || *merged[0].delta.Actual != 0.5 {
		t.Errorf("unpaid then paid merged to %+v", merged)
	}
}

// Every UsageDelta and BillingRoute field is covered by explicit merge rules (only Tokens, Calls, Estimated, and Actual merge).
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
			t.Fatalf("unhandled field kind for %s", name)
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
					t.Errorf("counter %s merge = %+v, %v", counters.Field(j).Name, merged.Tokens, ok)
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
					t.Errorf("deltas differing in Route.%s merged unexpectedly", routes.Field(j).Name)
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
				t.Errorf("deltas differing in %s failed to merge", name)
			}
		default:
			if ok {
				t.Errorf("deltas differing in %s merged to %+v", name, merged)
			}
		}
	}
}

// giveBack prepends unapplied items ahead of newer items and clears busy; heldHere returns errWriterBusy contention errors.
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
		t.Errorf("queue = %q, busy=%v, settled=%d", order, busy, settled)
	}
	db, err := st.open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if held := st.heldHere(db, writeSite(nil), time.Second, errWriterBusy); !errors.Is(held, errWriterBusy) {
		t.Errorf("heldHere = %v", held)
	}
}

// FlushUsage returns false on timeout while another connection holds the write lock, then drains once released.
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
		t.Error("FlushUsage returned true while write lock was held")
	}
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	flushed(t, st)
	if got := accountOf(t, st, id); !strings.HasPrefix(got, "1|1|0|0|0|1|") {
		t.Errorf("delta after unlock = %s", got)
	}
}

// LetGo and Close drain queued usage; subsequent deltas restart the writer after LetGo or apply inline after Close.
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
		t.Errorf("after LetGo = %s", got)
	}
	queue(t, st, id, usageCall(routeA, 1, 0, 1, 0))
	st.usage.mu.Lock()
	running := st.usage.running
	st.usage.mu.Unlock()
	if !running {
		t.Error("QueueUsage after LetGo did not start writer")
	}
	flushed(t, st)
	parkUsage(t, st)
	queue(t, st, id, usageCall(routeA, 10, 0, 1, 0))
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if got := accountOf(t, st, id); !strings.HasPrefix(got, "18|0|0|0|0|4|") {
		t.Errorf("after Close = %s", got)
	}
	queue(t, st, id, usageCall(routeA, 100, 0, 1, 0))
	if got := accountOf(t, st, id); !strings.HasPrefix(got, "118|0|0|0|0|5|") || waitingUsage(st) != 0 {
		t.Errorf("inline post-Close delta = %s", got)
	}
}

// Session-exact operations flush the usage queue beforehand, whereas aggregate/auxiliary operations do not flush it.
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
		{"SetLock with model", true, func() error { return st.SetLock(ctx, id, sessions.RuntimeLock{Model: "model-l"}) }},
		{"Update model", true, func() error { return st.Update(ctx, id, sessions.Change{Model: &model}) }},
		{"SetBillingRoute", true, func() error { return st.SetBillingRoute(ctx, id, "prov-s", "", nil) }},
		{"RecentRoute", true, func() error { _, err := st.RecentRoute(ctx, id); return err }},
		{"CacheClock", true, func() error { _, err := st.CacheClock(ctx, id); return err }},
		{"SetLock without model", false, func() error { return st.SetLock(ctx, id, sessions.RuntimeLock{Provider: "vendor"}) }},
		{"UsageTotals", false, func() error { _, err := st.UsageTotals(ctx, sessions.UsageTotalsQuery{}); return err }},
		{"UsageByTask", false, func() error { _, err := st.UsageByTask(ctx, id); return err }},
		{"CacheGeneration", false, func() error { _, err := st.CacheGeneration(ctx, id); return err }},
	} {
		queue(t, st, id, usageCall(routeA, 1, 0, 1, 0))
		if err := c.read(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if left := waitingUsage(st); (left == 0) != c.drains {
			t.Errorf("%s left %d queued deltas (want drains=%v)", c.name, left, c.drains)
		}
		flushed(t, st)
	}
}

func readStoredTokens(t *testing.T, dbPath, id string) (int64, int64, int64) {
	t.Helper()
	uri, err := sqlitex.URI(dbPath, "_pragma=busy_timeout(2000)")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var inTok, outTok, calls int64
	if err := db.QueryRowContext(t.Context(), `SELECT input_tokens, output_tokens, api_call_count FROM sessions WHERE id = ?`, id).
		Scan(&inTok, &outTok, &calls); err != nil {
		t.Fatalf("query %s for %s: %v", dbPath, id, err)
	}
	return inTok, outTok, calls
}

func TestFollowSwitchesDatabaseWithoutStallingUsageWrites(t *testing.T) {
	ctx := t.Context()

	t.Run("inline FlushUsage drains to first database before switch", func(t *testing.T) {
		dir := t.TempDir()
		st, _ := openTestStore(t, dir)
		t.Cleanup(func() { st.stopUsage(true) })

		id := usageSession(t, st, "")
		firstPath := st.currentPath()
		parkUsage(t, st)
		queue(t, st, id, usageCall(routeA, 12, 3, 1, 0), usageCall(routeA, 8, 2, 1, 0))

		secondPath := filepath.Join(dir, "second-inline.db")
		if err := st.config.Set(sqliteconfig.Path, secondPath); err != nil {
			t.Fatal(err)
		}

		start := time.Now()
		ok := st.FlushUsage(ctx, time.Second)
		elapsed := time.Since(start)
		if !ok || elapsed >= time.Second {
			t.Fatalf("FlushUsage returned %v in %v, want true under 1s", ok, elapsed)
		}

		inTok, outTok, calls := readStoredTokens(t, firstPath, id)
		if inTok != 20 || outTok != 5 || calls != 2 {
			t.Fatalf("first DB tokens = (%d, %d, %d), want (20, 5, 2)", inTok, outTok, calls)
		}

		// Clear the test-only parked stopping flag so follow can switch to the second database.
		st.usage.mu.Lock()
		st.usage.stopping = false
		st.usage.mu.Unlock()

		// The next plain write switches to the second database file.
		if _, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "cli"}); err != nil {
			t.Fatal(err)
		}
		if got := st.currentPath(); got != secondPath {
			t.Fatalf("currentPath after next write = %q, want %q", got, secondPath)
		}
	})

	t.Run("background writer drains to first database without stalling follow", func(t *testing.T) {
		dir := t.TempDir()
		st, _ := openTestStore(t, dir)
		t.Cleanup(func() { st.stopUsage(true) })
		cap := captureLog(t, zerolog.WarnLevel)

		id := usageSession(t, st, "")
		firstPath := st.currentPath()
		// Start and keep the background writer goroutine active.
		queue(t, st, id, usageCall(routeA, 5, 1, 1, 0))
		flushed(t, st)

		// Hold a write lock briefly so queued deltas sit in the live background writer while the path changes.
		addr, err := sqlitex.URI(firstPath, "_pragma=busy_timeout(0)&_txlock=immediate")
		if err != nil {
			t.Fatal(err)
		}
		blocker, err := sql.Open("sqlite", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer blocker.Close()
		held, err := blocker.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}

		queue(t, st, id, usageCall(routeA, 15, 4, 1, 0))
		secondPath := filepath.Join(dir, "second-bg.db")
		if err := st.config.Set(sqliteconfig.Path, secondPath); err != nil {
			held.Rollback()
			t.Fatal(err)
		}
		if err := held.Rollback(); err != nil {
			t.Fatal(err)
		}

		start := time.Now()
		ok := st.FlushUsage(ctx, time.Second)
		if !ok || time.Since(start) >= time.Second {
			t.Fatalf("background FlushUsage returned %v in %v, want true under 1s", ok, time.Since(start))
		}
		if _, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "cli"}); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed >= time.Second {
			t.Fatalf("background drain + switch took %v, want under 1s", elapsed)
		}
		if strings.Contains(cap.String(), "did not stop in time") {
			t.Fatalf("unexpected stop-wait warning in logs:\n%s", cap.String())
		}
		if got := st.currentPath(); got != secondPath {
			t.Fatalf("currentPath after next write = %q, want %q", got, secondPath)
		}
		inTok, outTok, calls := readStoredTokens(t, firstPath, id)
		if inTok != 20 || outTok != 5 || calls != 2 {
			t.Fatalf("first DB tokens after background drain = (%d, %d, %d), want (20, 5, 2)", inTok, outTok, calls)
		}
	})
}

// A read of one session waits only for the usage queued for that session: a session with nothing queued is read at once while
// another session's usage cannot land, and that usage lands once the queue drains. A listing that names its sessions waits for theirs.
func TestASessionWaitsOnlyForItsOwnUsage(t *testing.T) {
	t.Parallel()
	st := usageStore(t)
	held, other := usageSession(t, st, ""), usageSession(t, st, "")
	parkUsage(t, st)
	queue(t, st, held, usageCall(routeA, 5, 1, 1, 0.01))
	// A batch in flight keeps the queue from draining until the test lets it.
	st.usage.mu.Lock()
	st.usage.busy = true
	st.usage.mu.Unlock()
	if !st.flushUsageOf(t.Context(), other, time.Hour) {
		t.Error("a session with no usage queued waited for another session's usage")
	}
	if !st.flushUsageOfSessions(t.Context(), []string{other}, time.Hour) {
		t.Error("a listing of a session with no usage queued waited for another session's usage")
	}
	if st.flushUsageOf(t.Context(), held, time.Millisecond) {
		t.Error("a session's queued usage landed while the queue could not drain")
	}
	if st.flushUsageOfSessions(t.Context(), []string{other, held}, time.Millisecond) {
		t.Error("a listing named a session whose usage was queued and did not wait for it")
	}
	st.usage.mu.Lock()
	st.usage.busy = false
	st.usage.wake()
	st.usage.mu.Unlock()
	if !st.flushUsageOf(t.Context(), held, time.Minute) {
		t.Fatal("a session's queued usage did not land once the queue drained")
	}
	if got := accountOf(t, st, held); !strings.HasPrefix(got, "5|1|0|0|0|1|") {
		t.Errorf("the session's usage after the drain = %s", got)
	}
	st.usage.mu.Lock()
	left := len(st.usage.pending)
	st.usage.mu.Unlock()
	if left != 0 {
		t.Errorf("%d sessions are still listed as having usage queued after the drain", left)
	}
}
