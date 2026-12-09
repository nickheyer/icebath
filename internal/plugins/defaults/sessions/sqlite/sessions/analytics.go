package sessions

import (
	"context"
	"database/sql"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// insightWait is how long an insights read waits for another process's lock, the wait upstream gives the insights reads of a store it can
// write
const insightWait = time.Second

// startBound returns a moment as the store keeps the start of a session, in seconds since 1970. It reads the whole seconds and the
// nanoseconds apart, because the nanoseconds since 1970 of a moment before 1678 or after 2262 do not fit an int64: the zero time binds as
// its own moment in year 1, before every stored start
func startBound(after time.Time) float64 {
	return float64(after.Unix()) + float64(after.Nanosecond())/1e9
}

// windowed returns the condition, with its arguments, that takes the sessions of the profile, of every profile when it is empty, that
// started strictly after the moment. alias is the prefix of the columns of the sessions table, empty or "s.". A named profile is a
// condition of its own, so SQLite reads the sessions of one profile through the index of the profiles in start order
func windowed(alias, profile string, after time.Time) (string, []any) {
	where, args := alias+"started_at > ?", []any{startBound(after)}
	if profile != "" {
		where, args = where+" AND "+alias+"profile = ?", append(args, profile)
	}
	return where, args
}

// summed returns a sum as SQL gave it, nil for the NULL of a sum over no value
func summed(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	return &n.Int64
}

// averaged returns an average as SQL gave it, nil for the NULL of an average over no value
func averaged(n sql.NullFloat64) *float64 {
	if !n.Valid {
		return nil
	}
	return &n.Float64
}

// usedAt returns the latest start or write a read gave, in seconds since 1970, as a time. NULL and a value outside the trust window of
// sessions.Trusted give the zero time, so a time that a damaged or hand-edited row holds never reaches a client as a date
func usedAt(at sql.NullFloat64) time.Time {
	if !at.Valid || !sessions.Trusted(at.Float64) {
		return time.Time{}
	}
	return fromSeconds(at.Float64)
}

// dashboard runs one dashboard read on the store's readers, which wait for another process's lock as every plain read does, and returns
// the rows it gave in their order, each read by scan. A disk I/O error runs the read again, and every failure returns as the store's error
// for it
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

// DailyUsage groups the sessions by the calendar day they started on, as SQLite's localtime modifier reads it in the time zone of the
// process, oldest day first. A start SQLite cannot place on a calendar, which only a hand-edited row holds, is the empty day, first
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

// ModelUsage groups the sessions that have a model by that model, providers together, the most input plus output tokens first. An empty
// model is a group of its own, and a session whose model is NULL is left out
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

// UsageSummary sums the sessions in one row, also over no session, where the token and call sums are nil, the costs zero and the count
// zero. With modelRows it sums only the sessions whose model is set and not empty
func (s *store) UsageSummary(ctx context.Context, profile string, after time.Time, modelRows bool) (sessions.UsageRow, error) {
	where, args := windowed("", profile, after)
	if modelRows {
		where += ` AND model IS NOT NULL AND model != ''`
	}
	var row sessions.UsageRow
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		row = sessions.UsageRow{}
		var input, output, cacheRead, reasoning, calls sql.NullInt64
		// An aggregate without GROUP BY gives exactly one row, also over no session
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

// SessionRoutes groups the sessions whose model is set and not empty by model and billing provider, where a NULL provider and an empty
// one are the one empty provider, the most input plus output tokens first. LastUsed is the latest start and AverageTokens the mean of
// input plus output tokens per session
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

// RouteToolCalls sums the tool call counts of the sessions in the groups of SessionRoutes, in no set order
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

// CallRoutes groups the main loop attribution rows of the sessions, those with no task and a model that is not empty, by model and
// billing provider across base URLs and modes, the most input plus output tokens first. Sessions counts each session once, LastUsed is
// the latest write of a row and AverageTokens the mean of input plus output tokens per attribution row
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

// TaskRoutes groups the attribution rows with a task of the sessions by model, task and billing provider, the most input plus output
// tokens first. Sessions counts each session once and LastUsed is the latest write of a row. A helper call that named no route is stored
// under the model unknown with an empty provider, and is read that way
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

// ToolResults counts the tool results of every visibility in the sessions with the ids, by session id and then by tool name: the rows
// with the role tool and a tool name, rewound, folded and model-only rows included. A session with no such row has no entry. Every group
// of ids is one statement on one reader, which waits insightWait for another process's lock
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

// resultCounts adds the counts of tool results the query read, by session and tool name, to by, and closes the rows once read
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

// MessageStats counts the messages of every visibility in the sessions with the ids, rewound, folded and model-only rows included: all of
// them, and those of each role, which are nil over no message. Every group of ids is one statement on one reader, which waits insightWait
// for another process's lock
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

// added returns the sum of a count so far and the sum one more statement gave, nil while both are nil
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
