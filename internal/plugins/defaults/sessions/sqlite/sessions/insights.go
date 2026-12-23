package sessions

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/insights"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// assistantCallsIndex is the partial index over assistant messages with tool calls, forced via INDEXED BY.
const assistantCallsIndex = "idx_messages_assistant_calls_by_session"

// priced splits a usage entry's API call count into unpriced and subscription-included calls, counting token-only usage as 1 call.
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

// Usages returns per-model and per-task usage rows for ids, waiting up to insightWait for database locks.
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

// usageRows scans session_model_usage query rows and closes rows before returning.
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

// Calls returns display-visible tool calls matching names and per-role message counts for ids, using assistantCallsIndex.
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

// countRoles accumulates per-role message counts matching the SQL condition into by.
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

// namedCalls extracts calls matching names from scanned assistant rows and closes rows before returning.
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
