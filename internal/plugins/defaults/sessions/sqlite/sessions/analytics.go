package sessions

import (
	"context"
	"database/sql"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// insightWait bounds how long insights queries wait for a contending process lock.
const insightWait = time.Second

// startBound converts after to Unix seconds. Separating whole seconds from nanoseconds avoids
// int64 overflow for zero or out-of-range timestamps.
func startBound(after time.Time) float64 {
	return float64(after.Unix()) + float64(after.Nanosecond())/1e9
}

// windowed builds a WHERE predicate and argument list filtering sessions started strictly after after,
// optionally restricted to profile (using alias such as "" or "s.").
func windowed(alias, profile string, after time.Time) (string, []any) {
	where, args := alias+"started_at > ?", []any{startBound(after)}
	if profile != "" {
		where, args = where+" AND "+alias+"profile = ?", append(args, profile)
	}
	return where, args
}

// summed converts a nullable SQL integer sum to *int64 (nil when NULL).
func summed(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	return &n.Int64
}

// averaged converts a nullable SQL float average to *float64 (nil when NULL).
func averaged(n sql.NullFloat64) *float64 {
	if !n.Valid {
		return nil
	}
	return &n.Float64
}

// usedAt converts a Unix-seconds timestamp to time.Time, returning zero for NULL or untrusted values.
func usedAt(at sql.NullFloat64) time.Time {
	if !at.Valid || !sessions.Trusted(at.Float64) {
		return time.Time{}
	}
	return fromSeconds(at.Float64)
}

// dashboard executes a read-only analytics query with retries and scans each row with scan.
func (s *store) dashboard(ctx context.Context, query string, args []any,
	scan func(rows *sql.Rows, row *sessions.UsageRow) error) ([]sessions.UsageRow, error) {
	var out []sessions.UsageRow
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		out = nil
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var row sessions.UsageRow
			if err := scan(rows, &row); err != nil {
				return err
			}
			out = append(out, row)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// DailyUsage aggregates session metrics by local start calendar day in ascending date order.
// Timestamps that SQLite cannot map to a calendar day group under "".
func (s *store) DailyUsage(ctx context.Context, profile string, after time.Time) ([]sessions.UsageRow, error) {
	where, args := windowed("", profile, after)
	return s.dashboard(ctx, `SELECT COALESCE(date(started_at, 'unixepoch', 'localtime'), '') AS day, SUM(input_tokens), SUM(output_tokens), SUM(cache_read_tokens),
		SUM(reasoning_tokens), COALESCE(SUM(estimated_cost_usd), 0), COALESCE(SUM(actual_cost_usd), 0), COUNT(*), SUM(COALESCE(api_call_count, 0))
		FROM sessions WHERE `+where+` GROUP BY day ORDER BY day`, args, func(rows *sql.Rows, row *sessions.UsageRow) error {
		var input, output, cacheRead, reasoning, calls sql.NullInt64
		if err := rows.Scan(&row.Day, &input, &output, &cacheRead, &reasoning, &row.Estimated, &row.Actual, &row.Sessions, &calls); err != nil {
			return err
		}
		row.Input, row.Output, row.CacheRead, row.Reasoning, row.Calls = summed(input), summed(output), summed(cacheRead), summed(reasoning), summed(calls)
		return nil
	})
}

// ModelUsage aggregates session metrics by model (excluding NULL models), ordered by total tokens descending.
func (s *store) ModelUsage(ctx context.Context, profile string, after time.Time) ([]sessions.UsageRow, error) {
	where, args := windowed("", profile, after)
	return s.dashboard(ctx, `SELECT model, SUM(input_tokens), SUM(output_tokens), COALESCE(SUM(estimated_cost_usd), 0), COUNT(*),
		SUM(COALESCE(api_call_count, 0))
		FROM sessions WHERE `+where+` AND model IS NOT NULL
		GROUP BY model ORDER BY SUM(input_tokens) + SUM(output_tokens) DESC`, args, func(rows *sql.Rows, row *sessions.UsageRow) error {
		var input, output, calls sql.NullInt64
		if err := rows.Scan(&row.Model, &input, &output, &row.Estimated, &row.Sessions, &calls); err != nil {
			return err
		}
		row.Input, row.Output, row.Calls = summed(input), summed(output), summed(calls)
		return nil
	})
}

// UsageSummary returns aggregate session metrics in a single row, optionally restricted to sessions with a non-empty model.
func (s *store) UsageSummary(ctx context.Context, profile string, after time.Time, modelRows bool) (sessions.UsageRow, error) {
	where, args := windowed("", profile, after)
	if modelRows {
		where += ` AND model IS NOT NULL AND model != ''`
	}
	var row sessions.UsageRow
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		row = sessions.UsageRow{}
		var input, output, cacheRead, reasoning, calls sql.NullInt64
		// Aggregate without GROUP BY always produces a single row, even with zero matching sessions.
		if err := db.QueryRowContext(ctx, `SELECT SUM(input_tokens), SUM(output_tokens), SUM(cache_read_tokens), SUM(reasoning_tokens),
			COALESCE(SUM(estimated_cost_usd), 0), COALESCE(SUM(actual_cost_usd), 0), COUNT(*), SUM(COALESCE(api_call_count, 0))
			FROM sessions WHERE `+where, args...).Scan(&input, &output, &cacheRead, &reasoning, &row.Estimated, &row.Actual, &row.Sessions,
			&calls); err != nil {
			return err
		}
		row.Input, row.Output, row.CacheRead, row.Reasoning, row.Calls = summed(input), summed(output), summed(cacheRead), summed(reasoning), summed(calls)
		return nil
	})
	if err != nil {
		return sessions.UsageRow{}, err
	}
	return row, nil
}

// SessionRoutes aggregates non-empty-model session metrics by model and billing provider (normalizing NULL to ""),
// ordered by total tokens descending.
func (s *store) SessionRoutes(ctx context.Context, profile string, after time.Time) ([]sessions.UsageRow, error) {
	where, args := windowed("", profile, after)
	return s.dashboard(ctx, `SELECT model, COALESCE(billing_provider, ''), SUM(input_tokens), SUM(output_tokens), SUM(cache_read_tokens),
		SUM(reasoning_tokens), COALESCE(SUM(estimated_cost_usd), 0), COALESCE(SUM(actual_cost_usd), 0), COUNT(*), SUM(COALESCE(api_call_count, 0)),
		SUM(tool_call_count), MAX(started_at), AVG(input_tokens + output_tokens)
		FROM sessions WHERE `+where+` AND model IS NOT NULL AND model != ''
		GROUP BY model, COALESCE(billing_provider, '') ORDER BY SUM(input_tokens) + SUM(output_tokens) DESC`, args,
		func(rows *sql.Rows, row *sessions.UsageRow) error {
			var input, output, cacheRead, reasoning, calls, tools sql.NullInt64
			var last, average sql.NullFloat64
			if err := rows.Scan(&row.Model, &row.Provider, &input, &output, &cacheRead, &reasoning, &row.Estimated, &row.Actual, &row.Sessions, &calls,
				&tools, &last, &average); err != nil {
				return err
			}
			row.Input, row.Output, row.CacheRead, row.Reasoning = summed(input), summed(output), summed(cacheRead), summed(reasoning)
			row.Calls, row.ToolCalls, row.LastUsed, row.AverageTokens = summed(calls), summed(tools), usedAt(last), averaged(average)
			return nil
		})
}

// RouteToolCalls sums tool call counts across the (model, billing_provider) groups of SessionRoutes.
func (s *store) RouteToolCalls(ctx context.Context, profile string, after time.Time) ([]sessions.UsageRow, error) {
	where, args := windowed("", profile, after)
	return s.dashboard(ctx, `SELECT model, COALESCE(billing_provider, ''), SUM(COALESCE(tool_call_count, 0))
		FROM sessions WHERE `+where+` AND model IS NOT NULL AND model != ''
		GROUP BY model, COALESCE(billing_provider, '')`, args, func(rows *sql.Rows, row *sessions.UsageRow) error {
		var tools sql.NullInt64
		if err := rows.Scan(&row.Model, &row.Provider, &tools); err != nil {
			return err
		}
		row.ToolCalls = summed(tools)
		return nil
	})
}

// CallRoutes aggregates main-loop attribution rows (task == "", non-empty model) by model and billing provider,
// ordered by total tokens descending.
func (s *store) CallRoutes(ctx context.Context, profile string, after time.Time) ([]sessions.UsageRow, error) {
	where, args := windowed("s.", profile, after)
	return s.dashboard(ctx, `SELECT u.model, u.billing_provider, SUM(u.input_tokens), SUM(u.output_tokens), SUM(u.cache_read_tokens),
		SUM(u.reasoning_tokens), COALESCE(SUM(u.estimated_cost_usd), 0), COALESCE(SUM(u.actual_cost_usd), 0), COUNT(DISTINCT u.session_id),
		SUM(COALESCE(u.api_call_count, 0)), MAX(u.last_seen), AVG(u.input_tokens + u.output_tokens)
		FROM session_model_usage u JOIN sessions s ON s.id = u.session_id
		WHERE `+where+` AND u.model IS NOT NULL AND u.model != '' AND u.task = ''
		GROUP BY u.model, u.billing_provider ORDER BY SUM(u.input_tokens) + SUM(u.output_tokens) DESC`, args,
		func(rows *sql.Rows, row *sessions.UsageRow) error {
			var input, output, cacheRead, reasoning, calls sql.NullInt64
			var last, average sql.NullFloat64
			if err := rows.Scan(&row.Model, &row.Provider, &input, &output, &cacheRead, &reasoning, &row.Estimated, &row.Actual, &row.Sessions, &calls,
				&last, &average); err != nil {
				return err
			}
			row.Input, row.Output, row.CacheRead, row.Reasoning = summed(input), summed(output), summed(cacheRead), summed(reasoning)
			row.Calls, row.LastUsed, row.AverageTokens = summed(calls), usedAt(last), averaged(average)
			return nil
		})
}

// TaskRoutes aggregates task attribution rows (task != "") by model, task, and billing provider,
// ordered by total tokens descending.
func (s *store) TaskRoutes(ctx context.Context, profile string, after time.Time) ([]sessions.UsageRow, error) {
	where, args := windowed("s.", profile, after)
	return s.dashboard(ctx, `SELECT u.model, u.task, u.billing_provider, SUM(u.input_tokens), SUM(u.output_tokens), SUM(u.cache_read_tokens),
		SUM(u.reasoning_tokens), COALESCE(SUM(u.estimated_cost_usd), 0), COUNT(DISTINCT u.session_id), SUM(COALESCE(u.api_call_count, 0)),
		MAX(u.last_seen)
		FROM session_model_usage u JOIN sessions s ON s.id = u.session_id
		WHERE `+where+` AND u.task != ''
		GROUP BY u.model, u.task, u.billing_provider ORDER BY SUM(u.input_tokens) + SUM(u.output_tokens) DESC`, args,
		func(rows *sql.Rows, row *sessions.UsageRow) error {
			var input, output, cacheRead, reasoning, calls sql.NullInt64
			var last sql.NullFloat64
			if err := rows.Scan(&row.Model, &row.Task, &row.Provider, &input, &output, &cacheRead, &reasoning, &row.Estimated, &row.Sessions, &calls,
				&last); err != nil {
				return err
			}
			row.Input, row.Output, row.CacheRead, row.Reasoning = summed(input), summed(output), summed(cacheRead), summed(reasoning)
			row.Calls, row.LastUsed = summed(calls), usedAt(last)
			return nil
		})
}

// ToolResults counts tool result messages (including rewound, compacted, and model-only rows) by session ID and tool name.
func (s *store) ToolResults(ctx context.Context, ids []string) (map[string]map[string]int64, error) {
	var out map[string]map[string]int64
	err := s.readWaiting(ctx, insightWait, func(q querier) error {
		out = map[string]map[string]int64{}
		for _, group := range chunks(ids) {
			rows, err := q.QueryContext(ctx, `SELECT session_id, tool_name, COUNT(*) FROM messages
				WHERE session_id IN (`+marks(len(group))+`) AND role = 'tool' AND tool_name IS NOT NULL
				GROUP BY session_id, tool_name`, strings2any(group)...)
			if err != nil {
				return err
			}
			if err := resultCounts(rows, out); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// resultCounts accumulates tool result counts from rows into by and closes rows.
func resultCounts(rows *sql.Rows, by map[string]map[string]int64) error {
	defer rows.Close()
	for rows.Next() {
		var session, tool string
		var n int64
		if err := rows.Scan(&session, &tool, &n); err != nil {
			return err
		}
		if by[session] == nil {
			by[session] = map[string]int64{}
		}
		by[session][tool] += n
	}
	return rows.Err()
}

// MessageStats counts total and per-role messages across ids (including rewound, compacted, and model-only rows).
func (s *store) MessageStats(ctx context.Context, ids []string) (sessions.MessageStats, error) {
	var out sessions.MessageStats
	err := s.readWaiting(ctx, insightWait, func(q querier) error {
		out = sessions.MessageStats{}
		for _, group := range chunks(ids) {
			var total int64
			var user, assistant, tool sql.NullInt64
			if err := q.QueryRowContext(ctx, `SELECT COUNT(*), SUM(CASE WHEN role = 'user' THEN 1 ELSE 0 END),
				SUM(CASE WHEN role = 'assistant' THEN 1 ELSE 0 END), SUM(CASE WHEN role = 'tool' THEN 1 ELSE 0 END)
				FROM messages WHERE session_id IN (`+marks(len(group))+`)`, strings2any(group)...).Scan(&total, &user, &assistant, &tool); err != nil {
				return err
			}
			out.Total += total
			out.User, out.Assistant, out.Tool = added(out.User, user), added(out.Assistant, assistant), added(out.Tool, tool)
		}
		return nil
	})
	if err != nil {
		return sessions.MessageStats{}, err
	}
	return out, nil
}

// added sums a running nullable count with another nullable count, returning nil only when both are nil.
func added(so *int64, more sql.NullInt64) *int64 {
	if !more.Valid {
		return so
	}
	if so == nil {
		return summed(more)
	}
	n := *so + more.Int64
	return &n
}
