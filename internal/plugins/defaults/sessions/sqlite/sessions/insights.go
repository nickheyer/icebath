package sessions

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// assistantCallsIndex is the partial index of the assistant rows with tool calls. A read of those rows names it with INDEXED BY, so SQLite
// reads only them, by session, whatever its statistics say
const assistantCallsIndex = "idx_messages_assistant_calls_by_session"

// Calls whose cost could not be known and calls a subscription covers among those a usage counts, by its cost status: tokens counted with
// no call are one call
func priced(usage *sessionsv1.Usage) (int64, int64) {
	calls := usage.GetApiCalls()
	if calls == 0 && usage.GetInput()+usage.GetOutput()+usage.GetCacheRead()+usage.GetCacheWrite()+usage.GetReasoning() > 0 {
		calls = 1
	}
	switch usage.GetCostStatus() {
	case insights.Unpriced:
		return calls, 0
	case insights.Included:
		return 0, calls
	}
	return 0, 0
}

// What each model and task of the sessions of the ids took, as the usage writer and AuxiliaryUsage kept it, every group of ids in one
// query: each attribution row with its route and billing mode, its sums, and the cost status and source the latest report gave, empty
// where none did. The queries run on one reader, which waits insightWait for another process's lock
func (s *store) Usages(ctx context.Context, ids []string) ([]insights.Row, error) {
	var out []insights.Row
	err := s.readWaiting(ctx, insightWait, func(q querier) error {
		out = nil
		for _, group := range chunks(ids) {
			rows, err := q.QueryContext(ctx, `SELECT session_id, model, billing_provider, billing_base_url, billing_mode, task, api_call_count,
				input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, estimated_cost_usd, actual_cost_usd,
				unpriced_calls, included_calls, COALESCE(cost_status, ''), COALESCE(cost_source, '')
				FROM session_model_usage WHERE session_id IN (`+marks(len(group))+`)`, strings2any(group)...)
			if err != nil {
				return err
			}
			read, err := usageRows(rows)
			if err != nil {
				return err
			}
			out = append(out, read...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Rows of the per-model usage a query read, closed once read
func usageRows(rows *sql.Rows) ([]insights.Row, error) {
	defer rows.Close()
	var out []insights.Row
	for rows.Next() {
		var row insights.Row
		if err := rows.Scan(&row.Session, &row.Model, &row.Provider, &row.BaseURL, &row.Mode, &row.Task, &row.Calls, &row.Input, &row.Output,
			&row.CacheRead, &row.CacheWrite, &row.Reasoning, &row.Cost, &row.Actual, &row.Unpriced, &row.Included, &row.CostStatus,
			&row.CostSource); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// Calls of the tools named among the messages Messages reads for Display of the sessions of the ids, with their arguments and the time of
// the message that made them, and those messages by who wrote them, every group of ids in one query each, all on one reader, which waits
// insightWait for another process's lock. A message is decoded only where SQLite found one of the names among its calls, and the calls are
// read through assistantCallsIndex
func (s *store) Calls(ctx context.Context, ids, names []string) ([]sessions.Called, insights.Roles, error) {
	holding := make([]string, len(names))
	for i := range names {
		holding[i] = "instr(tool_calls, ?) > 0"
	}
	var calls []sessions.Called
	var by insights.Roles
	err := s.readWaiting(ctx, insightWait, func(q querier) error {
		calls, by = nil, insights.Roles{}
		for _, group := range chunks(ids) {
			of := `session_id IN (` + marks(len(group)) + `)` + visible(sessions.Display)
			if err := countRoles(ctx, q, of, group, &by); err != nil {
				return err
			}
			if len(names) == 0 {
				continue
			}
			rows, err := q.QueryContext(ctx, `SELECT session_id, tool_calls, timestamp FROM messages INDEXED BY `+assistantCallsIndex+` WHERE `+of+
				` AND role = 'assistant' AND tool_calls IS NOT NULL AND (`+strings.Join(holding, " OR ")+`)`,
				append(strings2any(group), strings2any(names)...)...)
			if err != nil {
				return err
			}
			found, err := namedCalls(rows, names)
			if err != nil {
				return err
			}
			calls = append(calls, found...)
		}
		return nil
	})
	if err != nil {
		return nil, insights.Roles{}, err
	}
	return calls, by, nil
}

// Adds the messages the condition takes, by who wrote them
func countRoles(ctx context.Context, q querier, of string, group []string, by *insights.Roles) error {
	rows, err := q.QueryContext(ctx, `SELECT role, COUNT(*) FROM messages WHERE `+of+` GROUP BY role`, strings2any(group)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var who string
		var n int64
		if err := rows.Scan(&who, &n); err != nil {
			return err
		}
		switch who {
		case "user":
			by.User += n
		case "assistant":
			by.Assistant += n
		case "tool":
			by.Tool += n
		}
	}
	return rows.Err()
}

// Calls of the tools named among the stored calls the query read, closed once read
func namedCalls(rows *sql.Rows, names []string) ([]sessions.Called, error) {
	defer rows.Close()
	var out []sessions.Called
	for rows.Next() {
		var session, stored string
		var at float64
		if err := rows.Scan(&session, &stored, &at); err != nil {
			return nil, err
		}
		for _, call := range decodeCalls(stored) {
			if slices.Contains(names, call.GetName()) {
				out = append(out, sessions.Called{Session: session, Tool: call.GetName(), Arguments: call.GetArguments(), At: fromSeconds(at)})
			}
		}
	}
	return out, rows.Err()
}
