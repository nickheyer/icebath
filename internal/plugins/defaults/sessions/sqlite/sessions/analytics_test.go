package sessions

import (
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// analyticsC is the cutoff timestamp for test queries; analyticsFar is beyond all seeded sessions.
const (
	analyticsC   = 1_750_000_000.0
	analyticsFar = analyticsC + 10*86400
)

// analyticsAt converts Unix seconds to time.Time.
func analyticsAt(seconds float64) time.Time {
	return fromSeconds(seconds)
}

// analyticsExec executes a statement in a store write transaction.
func analyticsExec(t *testing.T, st *store, query string, args ...any) {
	t.Helper()
	if err := st.write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), query, args...)
		return err
	}); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// analyticsRow inserts a row into table by merging columns over defaults.
func analyticsRow(t *testing.T, st *store, table string, defaults, columns map[string]any) {
	t.Helper()
	merged := maps.Clone(defaults)
	maps.Copy(merged, columns)
	names := slices.Sorted(maps.Keys(merged))
	values := make([]any, len(names))
	for i, name := range names {
		values[i] = merged[name]
	}
	analyticsExec(t, st, `INSERT INTO `+table+` (`+strings.Join(names, ", ")+`) VALUES (`+marks(len(names))+`)`, values...)
}

// analyticsSession inserts a default-profile CLI session started at started.
func analyticsSession(t *testing.T, st *store, id string, started float64, columns map[string]any) {
	t.Helper()
	analyticsRow(t, st, "sessions", map[string]any{"id": id, "profile": "default", "source": "cli", "started_at": started}, columns)
}

// analyticsUsage inserts a session_model_usage row at seen.
func analyticsUsage(t *testing.T, st *store, session, model, provider, task string, seen float64, columns map[string]any) {
	t.Helper()
	analyticsRow(t, st, "session_model_usage", map[string]any{"session_id": session, "model": model, "billing_provider": provider, "task": task,
		"api_call_count": 1, "first_seen": seen, "last_seen": seen}, columns)
}

// analyticsMessage inserts a message row for session at at.
func analyticsMessage(t *testing.T, st *store, session, role string, at float64, columns map[string]any) {
	t.Helper()
	analyticsRow(t, st, "messages", map[string]any{"session_id": session, "role": role, "content": "", "timestamp": at,
		"message_uid": fmt.Sprintf("%s-%v", session, at)}, columns)
}

// analyticsSessions seeds sessions across analyticsC spanning two local days, multiple models/providers,
// plus NULL and empty models.
func analyticsSessions(t *testing.T, st *store) {
	t.Helper()
	analyticsSession(t, st, "s-before", analyticsC-10, map[string]any{"model": "m-a", "billing_provider": "p-1", "input_tokens": 100,
		"output_tokens": 10, "api_call_count": 1, "estimated_cost_usd": 0.0})
	analyticsSession(t, st, "s-equal", analyticsC, map[string]any{"model": "m-a", "billing_provider": "p-1", "input_tokens": 1,
		"output_tokens": 1, "api_call_count": 1, "estimated_cost_usd": 0.0})
	analyticsSession(t, st, "s-a1", analyticsC+100, map[string]any{"model": "m-a", "billing_provider": "p-1", "input_tokens": 10,
		"output_tokens": 5, "cache_read_tokens": 2, "reasoning_tokens": 3, "api_call_count": 1, "estimated_cost_usd": 0.5, "tool_call_count": 2,
		"message_count": 1})
	analyticsSession(t, st, "s-a2", analyticsC+200, map[string]any{"model": "m-a", "billing_provider": "p-2", "input_tokens": 20,
		"output_tokens": 10, "api_call_count": 1, "estimated_cost_usd": 0.25})
	analyticsSession(t, st, "s-b", analyticsC+86400, map[string]any{"model": "m-b", "billing_provider": "p-1", "input_tokens": 7,
		"output_tokens": 3, "api_call_count": 1, "actual_cost_usd": 0.4, "cost_status": "final", "cost_source": "api"})
	analyticsSession(t, st, "s-none", analyticsC+300, nil)
	analyticsSession(t, st, "s-empty", analyticsC+400, map[string]any{"model": ""})
}

// analyticsCalls seeds main-loop and task attribution rows at and after analyticsC.
func analyticsCalls(t *testing.T, st *store) {
	t.Helper()
	analyticsSession(t, st, "u-old", analyticsC, nil)
	analyticsUsage(t, st, "u-old", "m-a", "p-1", "", 900, map[string]any{"input_tokens": 1000, "output_tokens": 1})
	analyticsUsage(t, st, "u-old", "m-v", "p-v", "vision", 901, map[string]any{"input_tokens": 500})
	analyticsSession(t, st, "u-1", analyticsC+10, nil)
	analyticsUsage(t, st, "u-1", "m-a", "p-1", "", 1001, map[string]any{"billing_base_url": "https://a", "estimated_cost_usd": 0.5,
		"input_tokens": 10, "output_tokens": 5, "cache_read_tokens": 1, "reasoning_tokens": 2})
	analyticsUsage(t, st, "u-1", "m-a", "p-1", "", 1002, map[string]any{"billing_base_url": "https://b", "billing_mode": "subscription_included",
		"estimated_cost_usd": 0.25, "input_tokens": 4, "output_tokens": 2})
	analyticsSession(t, st, "u-2", analyticsC+20, nil)
	analyticsUsage(t, st, "u-2", "m-a", "p-1", "", 1003, map[string]any{"input_tokens": 30, "output_tokens": 10})
	analyticsSession(t, st, "u-3", analyticsC+30, nil)
	analyticsUsage(t, st, "u-3", "m-a", "p-2", "", 1004, map[string]any{"input_tokens": 1, "output_tokens": 1})
	analyticsUsage(t, st, "u-1", "m-v", "p-v", "vision", 1005, map[string]any{"input_tokens": 50, "output_tokens": 5, "estimated_cost_usd": 0.1})
	analyticsUsage(t, st, "u-2", "m-v", "p-v", "vision", 1006, map[string]any{"input_tokens": 20, "output_tokens": 2, "cache_read_tokens": 4,
		"reasoning_tokens": 1})
	analyticsUsage(t, st, "u-1", "m-a", "p-1", "compression", 1007, map[string]any{"input_tokens": 3, "output_tokens": 1})
	analyticsUsage(t, st, "u-3", "unknown", "", "title_generation", 1008, nil)
}

// analyticsMessages seeds CLI, local, Telegram, and historical messages including inactive and model-only rows.
func analyticsMessages(t *testing.T, st *store) {
	t.Helper()
	skill := `[{"id":"k1","type":"function","function":{"name":"skill_view","arguments":"{\"name\":\"alpha\"}"}},` +
		`{"id":"k2","type":"function","function":{"name":"terminal","arguments":"{\"command\":\"ls\"}"}}]`
	analyticsSession(t, st, "m-old", analyticsC-1, nil)
	analyticsMessage(t, st, "m-old", "assistant", analyticsC-1, map[string]any{
		"tool_calls": `[{"id":"o1","type":"function","function":{"name":"skill_view","arguments":"{\"name\":\"old\"}"}}]`})
	analyticsSession(t, st, "m-cli", analyticsC, nil)
	analyticsMessage(t, st, "m-cli", "user", analyticsC+1, map[string]any{"content": "hi"})
	analyticsMessage(t, st, "m-cli", "assistant", analyticsC+2, map[string]any{"tool_calls": skill})
	analyticsMessage(t, st, "m-cli", "tool", analyticsC+3, map[string]any{"content": "ok", "tool_name": "terminal", "tool_call_id": "k2"})
	analyticsMessage(t, st, "m-cli", "tool", analyticsC+4, map[string]any{"content": "ok", "tool_call_id": "k1", "model_only": 1})
	analyticsMessage(t, st, "m-cli", "assistant", analyticsC+5, map[string]any{"content": "done", "active": 0})
	analyticsSession(t, st, "m-local", analyticsC+5, map[string]any{"source": "local", "surface": "cli"})
	analyticsMessage(t, st, "m-local", "user", analyticsC+6, map[string]any{"content": "q"})
	analyticsMessage(t, st, "m-local", "assistant", analyticsC+7, map[string]any{
		"tool_calls": `[{"id":"l1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a\"}"}}]`})
	analyticsMessage(t, st, "m-local", "tool", analyticsC+8, map[string]any{"content": "x", "tool_name": "read_file", "tool_call_id": "l1"})
	analyticsSession(t, st, "m-tg", analyticsC+10, map[string]any{"source": "telegram"})
	analyticsMessage(t, st, "m-tg", "assistant", analyticsC+11, map[string]any{
		"tool_calls": `[{"id":"t1","type":"function","function":{"name":"terminal","arguments":"{\"command\":\"icebath skill_manage list\"}"}}]`})
	analyticsMessage(t, st, "m-tg", "tool", analyticsC+12, map[string]any{"content": "x", "tool_name": "terminal", "tool_call_id": "t1"})
}

// analyticsText formats all fields of a UsageRow for deterministic comparison.
func analyticsText(row sessions.UsageRow) string {
	number := func(n *int64) string {
		if n == nil {
			return "nil"
		}
		return fmt.Sprint(*n)
	}
	mean := "nil"
	if row.AverageTokens != nil {
		mean = fmt.Sprint(*row.AverageTokens)
	}
	last := "zero"
	if !row.LastUsed.IsZero() {
		last = fmt.Sprint(seconds(row.LastUsed))
	}
	return fmt.Sprintf("day=%q model=%q provider=%q task=%q input=%s output=%s cache_read=%s cache_write=%s reasoning=%s estimated=%v actual=%v "+
		"sessions=%d calls=%s tool_calls=%s last=%s average=%s", row.Day, row.Model, row.Provider, row.Task, number(row.Input), number(row.Output),
		number(row.CacheRead), number(row.CacheWrite), number(row.Reasoning), row.Estimated, row.Actual, row.Sessions, number(row.Calls),
		number(row.ToolCalls), last, mean)
}

// analyticsTexts formats a slice of UsageRows in order.
func analyticsTexts(rows []sessions.UsageRow) []string {
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = analyticsText(row)
	}
	return out
}

// analyticsSame asserts that got matches want (in order, or as a multiset when sorted is true).
func analyticsSame(t *testing.T, read string, got []sessions.UsageRow, err error, sorted bool, want ...sessions.UsageRow) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", read, err)
	}
	have, wanted := analyticsTexts(got), analyticsTexts(want)
	if sorted {
		slices.Sort(have)
		slices.Sort(wanted)
	}
	if !slices.Equal(have, wanted) {
		t.Fatalf("%s returned\n%s\nwant\n%s", read, strings.Join(have, "\n"), strings.Join(wanted, "\n"))
	}
}

// analyticsN returns a pointer to n.
func analyticsN(n int64) *int64 {
	return &n
}

// analyticsMean returns a pointer to v.
func analyticsMean(v float64) *float64 {
	return &v
}

// DailyUsage groups sessions strictly after the cutoff by local calendar day in ascending order.
func TestAnalyticsDailyUsageGroupsTheWindowByLocalDay(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	analyticsSessions(t, st)
	first := time.Unix(analyticsC+100, 0).Local().Format(time.DateOnly)
	second := time.Unix(analyticsC+86400, 0).Local().Format(time.DateOnly)
	rows, err := st.DailyUsage(t.Context(), "", analyticsAt(analyticsC))
	analyticsSame(t, "DailyUsage", rows, err, false,
		sessions.UsageRow{Day: first, Input: analyticsN(30), Output: analyticsN(15), CacheRead: analyticsN(2), Reasoning: analyticsN(3), Estimated: 0.75,
			Sessions: 4, Calls: analyticsN(2)},
		sessions.UsageRow{Day: second, Input: analyticsN(7), Output: analyticsN(3), CacheRead: analyticsN(0), Reasoning: analyticsN(0), Actual: 0.4,
			Sessions: 1, Calls: analyticsN(1)})
	rows, err = st.DailyUsage(t.Context(), "", analyticsAt(analyticsFar))
	analyticsSame(t, "DailyUsage on empty window", rows, err, false)
}

// Timestamps that SQLite cannot place on a calendar group under "", ordered before dated days.
func TestAnalyticsDailyUsageKeepsAStartOffTheCalendar(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	analyticsSession(t, st, "far", 1e15, map[string]any{"input_tokens": 1})
	analyticsSession(t, st, "near", analyticsC+1, map[string]any{"input_tokens": 2})
	rows, err := st.DailyUsage(t.Context(), "", analyticsAt(analyticsC))
	analyticsSame(t, "DailyUsage", rows, err, false,
		sessions.UsageRow{Day: "", Input: analyticsN(1), Output: analyticsN(0), CacheRead: analyticsN(0), Reasoning: analyticsN(0), Sessions: 1,
			Calls: analyticsN(0)},
		sessions.UsageRow{Day: time.Unix(analyticsC+1, 0).Local().Format(time.DateOnly), Input: analyticsN(2), Output: analyticsN(0),
			CacheRead: analyticsN(0), Reasoning: analyticsN(0), Sessions: 1, Calls: analyticsN(0)})
}

// Analytics queries return deep copies that cannot mutate subsequent query results.
func TestAnalyticsRowsAreTheCallers(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	analyticsSessions(t, st)
	rows, err := st.DailyUsage(t.Context(), "", analyticsAt(analyticsC))
	if err != nil || len(rows) == 0 {
		t.Fatalf("DailyUsage returned %v, %v", rows, err)
	}
	rows[0].Sessions = -1
	*rows[0].Input = -1
	again, err := st.DailyUsage(t.Context(), "", analyticsAt(analyticsC))
	if err != nil || again[0].Sessions != 4 || *again[0].Input != 30 {
		t.Fatalf("mutated row affected subsequent query: %v, %v", analyticsTexts(again), err)
	}
}

// ModelUsage groups by model (including "", excluding NULL) ordered by total tokens descending.
func TestAnalyticsModelUsageKeepsTheEmptyModelAndDropsANullOne(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	analyticsSessions(t, st)
	rows, err := st.ModelUsage(t.Context(), "", analyticsAt(analyticsC))
	analyticsSame(t, "ModelUsage", rows, err, false,
		sessions.UsageRow{Model: "m-a", Input: analyticsN(30), Output: analyticsN(15), Estimated: 0.75, Sessions: 2, Calls: analyticsN(2)},
		sessions.UsageRow{Model: "m-b", Input: analyticsN(7), Output: analyticsN(3), Sessions: 1, Calls: analyticsN(1)},
		sessions.UsageRow{Model: "", Input: analyticsN(0), Output: analyticsN(0), Sessions: 1, Calls: analyticsN(0)})
	rows, err = st.ModelUsage(t.Context(), "", analyticsAt(analyticsFar))
	analyticsSame(t, "ModelUsage on empty window", rows, err, false)
}

// UsageSummary aggregates all sessions (or only non-empty model sessions when modelRows is true).
func TestAnalyticsUsageSummaryAndItsModelRows(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	analyticsSessions(t, st)
	every := sessions.UsageRow{Input: analyticsN(37), Output: analyticsN(18), CacheRead: analyticsN(2), Reasoning: analyticsN(3), Estimated: 0.75,
		Actual: 0.4, Sessions: 5, Calls: analyticsN(3)}
	modelled := every
	modelled.Sessions = 3
	for _, c := range []struct {
		after     float64
		modelRows bool
		want      sessions.UsageRow
	}{{analyticsC, false, every}, {analyticsC, true, modelled}, {analyticsFar, false, sessions.UsageRow{}}, {analyticsFar, true, sessions.UsageRow{}}} {
		row, err := st.UsageSummary(t.Context(), "", analyticsAt(c.after), c.modelRows)
		analyticsSame(t, fmt.Sprintf("UsageSummary after %v with modelRows %t", c.after, c.modelRows), []sessions.UsageRow{row}, err, false, c.want)
	}
}

// SessionRoutes groups non-empty-model sessions by (model, billing_provider) ordered by total tokens descending.
func TestAnalyticsSessionRoutesSplitTheProviders(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	analyticsSessions(t, st)
	rows, err := st.SessionRoutes(t.Context(), "", analyticsAt(analyticsC))
	analyticsSame(t, "SessionRoutes", rows, err, false,
		sessions.UsageRow{Model: "m-a", Provider: "p-2", Input: analyticsN(20), Output: analyticsN(10), CacheRead: analyticsN(0), Reasoning: analyticsN(0),
			Estimated: 0.25, Sessions: 1, Calls: analyticsN(1), ToolCalls: analyticsN(0), LastUsed: analyticsAt(analyticsC + 200),
			AverageTokens: analyticsMean(30)},
		sessions.UsageRow{Model: "m-a", Provider: "p-1", Input: analyticsN(10), Output: analyticsN(5), CacheRead: analyticsN(2), Reasoning: analyticsN(3),
			Estimated: 0.5, Sessions: 1, Calls: analyticsN(1), ToolCalls: analyticsN(2), LastUsed: analyticsAt(analyticsC + 100),
			AverageTokens: analyticsMean(15)},
		sessions.UsageRow{Model: "m-b", Provider: "p-1", Input: analyticsN(7), Output: analyticsN(3), CacheRead: analyticsN(0), Reasoning: analyticsN(0),
			Actual: 0.4, Sessions: 1, Calls: analyticsN(1), ToolCalls: analyticsN(0), LastUsed: analyticsAt(analyticsC + 86400),
			AverageTokens: analyticsMean(10)})
	rows, err = st.SessionRoutes(t.Context(), "", analyticsAt(analyticsFar))
	analyticsSame(t, "SessionRoutes on empty window", rows, err, false)
}

// RouteToolCalls returns tool call sums for the same groups as SessionRoutes.
func TestAnalyticsRouteToolCallsFollowTheSessionRoutes(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	analyticsSessions(t, st)
	rows, err := st.RouteToolCalls(t.Context(), "", analyticsAt(analyticsC))
	analyticsSame(t, "RouteToolCalls", rows, err, true,
		sessions.UsageRow{Model: "m-a", Provider: "p-1", ToolCalls: analyticsN(2)},
		sessions.UsageRow{Model: "m-a", Provider: "p-2", ToolCalls: analyticsN(0)},
		sessions.UsageRow{Model: "m-b", Provider: "p-1", ToolCalls: analyticsN(0)})
	rows, err = st.RouteToolCalls(t.Context(), "", analyticsAt(analyticsFar))
	analyticsSame(t, "RouteToolCalls on empty window", rows, err, false)
}

// SessionRoutes and RouteToolCalls coalesce NULL and empty billing providers into "".
func TestAnalyticsSessionRoutesMergeANullProviderWithAnEmptyOne(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	analyticsSession(t, st, "r-null", analyticsC+1, map[string]any{"model": "m-a", "input_tokens": 4, "tool_call_count": 1})
	analyticsSession(t, st, "r-empty", analyticsC+2, map[string]any{"model": "m-a", "billing_provider": "", "input_tokens": 2, "tool_call_count": 3})
	rows, err := st.SessionRoutes(t.Context(), "", analyticsAt(analyticsC))
	analyticsSame(t, "SessionRoutes", rows, err, false,
		sessions.UsageRow{Model: "m-a", Input: analyticsN(6), Output: analyticsN(0), CacheRead: analyticsN(0), Reasoning: analyticsN(0), Sessions: 2,
			Calls: analyticsN(0), ToolCalls: analyticsN(4), LastUsed: analyticsAt(analyticsC + 2), AverageTokens: analyticsMean(3)})
	rows, err = st.RouteToolCalls(t.Context(), "", analyticsAt(analyticsC))
	analyticsSame(t, "RouteToolCalls", rows, err, false, sessions.UsageRow{Model: "m-a", ToolCalls: analyticsN(4)})
}

// CallRoutes aggregates main-loop attribution rows (task == "") strictly after the cutoff.
func TestAnalyticsCallRoutesReadTheMainLoopRowsOnly(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	analyticsCalls(t, st)
	rows, err := st.CallRoutes(t.Context(), "", analyticsAt(analyticsC))
	analyticsSame(t, "CallRoutes", rows, err, false,
		sessions.UsageRow{Model: "m-a", Provider: "p-1", Input: analyticsN(44), Output: analyticsN(17), CacheRead: analyticsN(1), Reasoning: analyticsN(2),
			Estimated: 0.75, Sessions: 2, Calls: analyticsN(3), LastUsed: analyticsAt(1003), AverageTokens: analyticsMean(61.0 / 3)},
		sessions.UsageRow{Model: "m-a", Provider: "p-2", Input: analyticsN(1), Output: analyticsN(1), CacheRead: analyticsN(0), Reasoning: analyticsN(0),
			Sessions: 1, Calls: analyticsN(1), LastUsed: analyticsAt(1004), AverageTokens: analyticsMean(2)})
	rows, err = st.CallRoutes(t.Context(), "", analyticsAt(analyticsFar))
	analyticsSame(t, "CallRoutes on empty window", rows, err, false)
}

// CallRoutes sums actual_cost_usd across attribution rows.
func TestAnalyticsCallRoutesSumTheBilledCost(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	analyticsSession(t, st, "c-1", analyticsC+5, nil)
	analyticsUsage(t, st, "c-1", "m-a", "p-1", "", 10, map[string]any{"actual_cost_usd": 0.25, "cost_status": "final", "cost_source": "api",
		"input_tokens": 1, "output_tokens": 1})
	analyticsUsage(t, st, "c-1", "m-a", "p-1", "", 11, map[string]any{"billing_base_url": "https://b", "actual_cost_usd": 0.5, "input_tokens": 1,
		"output_tokens": 1})
	rows, err := st.CallRoutes(t.Context(), "", analyticsAt(analyticsC))
	if err != nil || len(rows) != 1 || rows[0].Actual != 0.75 || rows[0].Sessions != 1 || *rows[0].Calls != 2 {
		t.Fatalf("CallRoutes returned %v, %v, want 1 row with actual=0.75, sessions=1, calls=2", analyticsTexts(rows), err)
	}
}

// TaskRoutes aggregates task attribution rows (task != "") strictly after the cutoff.
func TestAnalyticsTaskRoutesReadTheTaskRowsOnly(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	analyticsCalls(t, st)
	rows, err := st.TaskRoutes(t.Context(), "", analyticsAt(analyticsC))
	analyticsSame(t, "TaskRoutes", rows, err, false,
		sessions.UsageRow{Model: "m-v", Task: "vision", Provider: "p-v", Input: analyticsN(70), Output: analyticsN(7), CacheRead: analyticsN(4),
			Reasoning: analyticsN(1), Estimated: 0.1, Sessions: 2, Calls: analyticsN(2), LastUsed: analyticsAt(1006)},
		sessions.UsageRow{Model: "m-a", Task: "compression", Provider: "p-1", Input: analyticsN(3), Output: analyticsN(1), CacheRead: analyticsN(0),
			Reasoning: analyticsN(0), Sessions: 1, Calls: analyticsN(1), LastUsed: analyticsAt(1007)},
		sessions.UsageRow{Model: "unknown", Task: "title_generation", Input: analyticsN(0), Output: analyticsN(0), CacheRead: analyticsN(0),
			Reasoning: analyticsN(0), Sessions: 1, Calls: analyticsN(1), LastUsed: analyticsAt(1008)})
	rows, err = st.TaskRoutes(t.Context(), "", analyticsAt(analyticsFar))
	analyticsSame(t, "TaskRoutes on empty window", rows, err, false)
}

// Missing or untrusted last_seen values yield a zero LastUsed timestamp.
func TestAnalyticsLastUseNeedsATrustedTime(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	analyticsSession(t, st, "w-1", analyticsC+1, nil)
	analyticsUsage(t, st, "w-1", "m-a", "p-1", "", 0, map[string]any{"last_seen": nil})
	analyticsUsage(t, st, "w-1", "m-b", "p-1", "", -5, nil)
	analyticsUsage(t, st, "w-1", "m-a", "p-1", "vision", 0, map[string]any{"last_seen": nil})
	for name, read := range map[string]func() ([]sessions.UsageRow, error){
		"CallRoutes": func() ([]sessions.UsageRow, error) { return st.CallRoutes(t.Context(), "", analyticsAt(analyticsC)) },
		"TaskRoutes": func() ([]sessions.UsageRow, error) { return st.TaskRoutes(t.Context(), "", analyticsAt(analyticsC)) },
	} {
		rows, err := read()
		if err != nil || len(rows) == 0 {
			t.Fatalf("%s returned %v, %v", name, rows, err)
		}
		for _, row := range rows {
			if !row.LastUsed.IsZero() {
				t.Fatalf("%s returned LastUsed=%v for untrusted/missing timestamp", name, row.LastUsed)
			}
		}
	}
}

// All dashboard queries filter by profile when specified or aggregate across all profiles when empty.
func TestAnalyticsDashboardReadsTakeTheProfile(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	analyticsSession(t, st, "p-home", analyticsC+1, map[string]any{"model": "m-a", "billing_provider": "p-1", "input_tokens": 1})
	analyticsUsage(t, st, "p-home", "m-a", "p-1", "", 10, map[string]any{"input_tokens": 1})
	analyticsUsage(t, st, "p-home", "m-a", "p-1", "vision", 10, map[string]any{"input_tokens": 1})
	analyticsSession(t, st, "p-work", analyticsC+2, map[string]any{"profile": "work", "model": "m-a", "billing_provider": "p-1", "input_tokens": 2})
	analyticsUsage(t, st, "p-work", "m-a", "p-1", "", 11, map[string]any{"input_tokens": 2})
	analyticsUsage(t, st, "p-work", "m-a", "p-1", "vision", 11, map[string]any{"input_tokens": 2})
	after := analyticsAt(analyticsC)
	for _, c := range []struct {
		profile string
		input   int64
		count   int64
	}{{"", 3, 2}, {"default", 1, 1}, {"work", 2, 1}, {"nobody", 0, 0}} {
		reads := map[string]func() ([]sessions.UsageRow, error){
			"DailyUsage":    func() ([]sessions.UsageRow, error) { return st.DailyUsage(t.Context(), c.profile, after) },
			"ModelUsage":    func() ([]sessions.UsageRow, error) { return st.ModelUsage(t.Context(), c.profile, after) },
			"SessionRoutes": func() ([]sessions.UsageRow, error) { return st.SessionRoutes(t.Context(), c.profile, after) },
			"CallRoutes":    func() ([]sessions.UsageRow, error) { return st.CallRoutes(t.Context(), c.profile, after) },
			"TaskRoutes":    func() ([]sessions.UsageRow, error) { return st.TaskRoutes(t.Context(), c.profile, after) },
			"UsageSummary": func() ([]sessions.UsageRow, error) {
				row, err := st.UsageSummary(t.Context(), c.profile, after, false)
				return []sessions.UsageRow{row}, err
			},
		}
		for name, read := range reads {
			rows, err := read()
			if err != nil {
				t.Fatalf("%s of %q: %v", name, c.profile, err)
			}
			var input, count int64
			for _, row := range rows {
				if row.Input != nil {
					input += *row.Input
				}
				count += row.Sessions
			}
			if input != c.input || count != c.count {
				t.Fatalf("%s(%q) = %d tokens over %d sessions, want %d over %d", name, c.profile, input, count, c.input, c.count)
			}
		}
		tools, err := st.RouteToolCalls(t.Context(), c.profile, after)
		if err != nil || (len(tools) == 0) != (c.count == 0) {
			t.Fatalf("RouteToolCalls(%q) returned %v, %v", c.profile, analyticsTexts(tools), err)
		}
	}
}

// Zero time.Time includes sessions started at Unix epoch 0 without overflow, while time.Unix(0, 0) excludes them.
func TestAnalyticsTheZeroTimeTakesEverySession(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	analyticsSession(t, st, "z-0", 0, map[string]any{"model": "m-a", "input_tokens": 5, "api_call_count": 1})
	if bound := startBound(time.Time{}); bound != -62135596800 {
		t.Fatalf("startBound(zero) = %v, want -62135596800", bound)
	}
	if bound := startBound(time.Unix(12, 500_000_000)); bound != 12.5 {
		t.Fatalf("startBound(12.5s) = %v, want 12.5", bound)
	}
	day := time.Unix(0, 0).Local().Format(time.DateOnly)
	rows, err := st.DailyUsage(t.Context(), "", time.Time{})
	analyticsSame(t, "DailyUsage from zero time", rows, err, false, sessions.UsageRow{Day: day, Input: analyticsN(5), Output: analyticsN(0),
		CacheRead: analyticsN(0), Reasoning: analyticsN(0), Sessions: 1, Calls: analyticsN(1)})
	row, err := st.UsageSummary(t.Context(), "", time.Time{}, false)
	analyticsSame(t, "UsageSummary from zero time", []sessions.UsageRow{row}, err, false, sessions.UsageRow{Input: analyticsN(5),
		Output: analyticsN(0), CacheRead: analyticsN(0), Reasoning: analyticsN(0), Sessions: 1, Calls: analyticsN(1)})
	routes, err := st.SessionRoutes(t.Context(), "", time.Time{})
	if err != nil || len(routes) != 1 || !routes[0].LastUsed.Equal(time.Unix(0, 0)) {
		t.Fatalf("SessionRoutes from zero time = %v, %v, want Unix epoch LastUsed", analyticsTexts(routes), err)
	}
	rows, err = st.DailyUsage(t.Context(), "", time.Unix(0, 0))
	analyticsSame(t, "DailyUsage after Unix epoch", rows, err, false)
	row, err = st.UsageSummary(t.Context(), "", time.Unix(0, 0), false)
	analyticsSame(t, "UsageSummary after Unix epoch", []sessions.UsageRow{row}, err, false, sessions.UsageRow{})
}

// analyticsIDs pads first and rest with 1000 nonexistent IDs so queries span multiple SQLite chunks.
func analyticsIDs(first string, rest ...string) []string {
	ids := []string{first}
	for i := range 1000 {
		ids = append(ids, fmt.Sprintf("absent-%d", i))
	}
	return append(ids, rest...)
}

// ToolResults counts named tool-role messages across all visibilities and aggregates across chunked queries.
func TestAnalyticsToolResultsNeedAToolName(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	analyticsMessages(t, st)
	analyticsMessage(t, st, "m-local", "tool", analyticsC+9, map[string]any{"content": "y", "tool_name": "read_file", "active": 0})
	counts, err := st.ToolResults(t.Context(), analyticsIDs("m-cli", "m-local", "m-tg"))
	want := map[string]map[string]int64{"m-cli": {"terminal": 1}, "m-local": {"read_file": 2}, "m-tg": {"terminal": 1}}
	if err != nil || fmt.Sprint(counts) != fmt.Sprint(want) {
		t.Fatalf("ToolResults returned %v, %v, want %v", counts, err, want)
	}
	counts, err = st.ToolResults(t.Context(), []string{"m-cli", "m-local"})
	if want := map[string]map[string]int64{"m-cli": {"terminal": 1}, "m-local": {"read_file": 2}}; err != nil || fmt.Sprint(counts) != fmt.Sprint(want) {
		t.Fatalf("ToolResults(2 sessions) = %v, %v, want %v", counts, err, want)
	}
	for _, ids := range [][]string{nil, {"nope"}} {
		if counts, err := st.ToolResults(t.Context(), ids); err != nil || counts == nil || len(counts) != 0 {
			t.Fatalf("ToolResults(%v) = %v, %v, want empty map", ids, counts, err)
		}
	}
}

// MessageStats counts messages across all visibilities and aggregates across chunked queries, returning nil role counts when empty.
func TestAnalyticsMessageStatsOverRowsAndOverNone(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	analyticsMessages(t, st)
	text := func(stats sessions.MessageStats) string {
		role := func(n *int64) string {
			if n == nil {
				return "nil"
			}
			return fmt.Sprint(*n)
		}
		return fmt.Sprintf("total=%d user=%s assistant=%s tool=%s", stats.Total, role(stats.User), role(stats.Assistant), role(stats.Tool))
	}
	for _, c := range []struct {
		ids  []string
		want string
	}{
		{analyticsIDs("m-cli", "m-local", "m-tg"), "total=10 user=2 assistant=4 tool=4"},
		{[]string{"m-cli", "m-local"}, "total=8 user=2 assistant=3 tool=3"},
		{[]string{"m-tg"}, "total=2 user=0 assistant=1 tool=1"},
		{[]string{"nope"}, "total=0 user=nil assistant=nil tool=nil"},
		{nil, "total=0 user=nil assistant=nil tool=nil"},
	} {
		stats, err := st.MessageStats(t.Context(), c.ids)
		if err != nil || text(stats) != c.want {
			t.Fatalf("MessageStats(%d IDs) = %s, %v, want %s", len(c.ids), text(stats), err, c.want)
		}
	}
}
