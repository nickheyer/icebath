package sessions

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
)

// The usage rows of the insights report carry every attribution row of the sessions asked for as the usage writes kept it: the route with
// its billing mode, the sums with the billed cost, and the cost status and source the latest report gave, empty where none did. The rows
// of many ids come from several statements
func TestInsightsUsagesCarryTheRouteAndTheCostLabels(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	analyticsSession(t, st, "q-1", analyticsC, nil)
	analyticsUsage(t, st, "q-1", "m-a", "p-1", "", 10, map[string]any{"billing_base_url": "https://a", "billing_mode": "subscription_included",
		"cost_status": "final", "cost_source": "api", "actual_cost_usd": 0.5, "estimated_cost_usd": 0.25, "input_tokens": 3, "output_tokens": 2,
		"cache_read_tokens": 4, "cache_write_tokens": 5, "reasoning_tokens": 6, "included_calls": 1})
	analyticsUsage(t, st, "q-1", "m-v", "p-v", "vision", 11, map[string]any{"input_tokens": 7, "unpriced_calls": 1})
	analyticsSession(t, st, "q-2", analyticsC, nil)
	analyticsUsage(t, st, "q-2", "m-b", "", "", 12, nil)
	analyticsSession(t, st, "q-3", analyticsC, nil)
	analyticsUsage(t, st, "q-3", "m-c", "p-1", "", 13, nil)
	rows, err := st.Usages(t.Context(), analyticsIDs("q-1", "q-2"))
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(rows))
	for i, row := range rows {
		got[i] = fmt.Sprintf("%s %s %s %s %s %s status=%q source=%q %+v", row.Session, row.Model, row.Provider, row.BaseURL, row.Mode, row.Task,
			row.CostStatus, row.CostSource, row.Usage)
	}
	slices.Sort(got)
	want := []string{
		"q-1 m-a p-1 https://a subscription_included  status=\"final\" source=\"api\" " + fmt.Sprintf("%+v", insights.Usage{Calls: 1, Input: 3,
			Output: 2, CacheRead: 4, CacheWrite: 5, Reasoning: 6, Cost: 0.25, Actual: 0.5, Included: 1}),
		"q-1 m-v p-v   vision status=\"\" source=\"\" " + fmt.Sprintf("%+v", insights.Usage{Calls: 1, Input: 7, Unpriced: 1}),
		"q-2 m-b     status=\"\" source=\"\" " + fmt.Sprintf("%+v", insights.Usage{Calls: 1}),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Usages gave\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if rows, err := st.Usages(t.Context(), nil); err != nil || len(rows) != 0 {
		t.Fatalf("Usages of no id gave %v, %v", rows, err)
	}
}

// The skill calls of the insights report are the calls named among the messages a user sees, read through the index of the assistant rows
// with tool calls: a name that only shows in the arguments of another tool's call, a rewound message and a session not asked for give no
// call. The messages by who wrote them count the messages a user sees, where the message counts of MessageStats count every stored row
func TestInsightsCallsReadTheShownSkillCalls(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	analyticsMessages(t, st)
	analyticsMessage(t, st, "m-local", "assistant", analyticsC+9, map[string]any{"active": 0,
		"tool_calls": `[{"id":"r1","type":"function","function":{"name":"skill_manage","arguments":"{\"name\":\"gone\"}"}}]`})
	ids := analyticsIDs("m-cli", "m-local", "m-tg")
	calls, roles, err := st.Calls(t.Context(), ids, []string{"skill_view", "skill_manage"})
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0].Session != "m-cli" || calls[0].Tool != "skill_view" || calls[0].Arguments != `{"name":"alpha"}` ||
		!calls[0].At.Equal(analyticsAt(analyticsC+2)) {
		t.Fatalf("Calls gave %+v, want the one shown skill_view call of m-cli", calls)
	}
	if roles != (insights.Roles{User: 2, Assistant: 3, Tool: 3}) {
		t.Fatalf("Calls counted the shown messages as %+v, want 2 from the user, 3 from the assistant and 3 tool results", roles)
	}
	stored, err := st.MessageStats(t.Context(), ids)
	if err != nil || stored.Total != 11 || *stored.User != 2 || *stored.Assistant != 5 || *stored.Tool != 4 {
		t.Fatalf("MessageStats gave %+v, %v, want 11 stored messages: 2 from the user, 5 from the assistant and 4 tool results", stored, err)
	}
	if calls, roles, err := st.Calls(t.Context(), ids, nil); err != nil || len(calls) != 0 || roles != (insights.Roles{User: 2, Assistant: 3, Tool: 3}) {
		t.Fatalf("Calls of no tool name gave %+v, %+v, %v, want no call and the same messages", calls, roles, err)
	}
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	ledgerPlan(t, db, assistantCallsIndex, `SELECT session_id, tool_calls, timestamp FROM messages INDEXED BY `+assistantCallsIndex+
		` WHERE session_id IN (?)`+visible(sessions.Display)+` AND role = 'assistant' AND tool_calls IS NOT NULL AND (instr(tool_calls, ?) > 0)`,
		"m-cli", "skill_view")
}
