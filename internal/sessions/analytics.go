package sessions

import (
	"context"
	"time"
)

// Analytics reads what the sessions used, for the usage dashboard and the insights report. Every verb is one read that never drains the
// usage queue and returns rows the caller owns. Sums follow SQL: a token or call sum over no rows is nil, a cost sum over no rows is zero,
// a count is zero and an average over no rows is nil. Rows whose order the verb does not state, and rows that tie in the stated order,
// come in no set order.
//
// The dashboard reads take the sessions of profile, every profile when it is empty, that started strictly after the given time. The reads
// of usage rows read the attribution rows that the usage writer keeps (see Usage), where an unset provider, base URL or mode is empty
// text, and the reads of sessions read the counters of the session rows, where an unset billing provider is empty text too.
//
// The insights report takes the sessions that started at or after the first moment of its window, those of the source it asks for when it
// asks for one: a session whose surface, or source when it has no surface, is that source, or whose source is. It reads them with
// Records.Bare, their attribution rows with Tallies.Usages, the skill tool calls and the messages a user sees with Tallies.Calls, and the
// tool calls a user sees with Tallies.ToolCalls. ToolResults and MessageStats count every stored row of those sessions, rewound and folded
// rows included, so the report can state what is stored beside what is shown.
type Analytics interface {
	// DailyUsage groups the sessions by the calendar day they started on, in the local time zone of the process, oldest day first: Day,
	// Input, Output, CacheRead, Reasoning, Estimated, Actual, Sessions and Calls
	DailyUsage(ctx context.Context, profile string, after time.Time) ([]UsageRow, error)
	// ModelUsage groups the sessions that have a model by that model, providers together, the most input plus output tokens first. An
	// empty model is a group of its own, and a session with no model is left out: Model, Input, Output, Estimated, Sessions and Calls
	ModelUsage(ctx context.Context, profile string, after time.Time) ([]UsageRow, error)
	// UsageSummary sums the sessions in one row, with modelRows only those whose model is set and not empty: Input, Output, CacheRead,
	// Reasoning, Estimated, Actual, Sessions and Calls
	UsageSummary(ctx context.Context, profile string, after time.Time, modelRows bool) (UsageRow, error)
	// SessionRoutes groups the sessions whose model is set and not empty by model and billing provider, the most input plus output tokens
	// first: Model, Provider, Input, Output, CacheRead, Reasoning, Estimated, Actual, Sessions, Calls, ToolCalls, LastUsed as the latest
	// start, and AverageTokens as the mean of input plus output tokens per session
	SessionRoutes(ctx context.Context, profile string, after time.Time) ([]UsageRow, error)
	// RouteToolCalls groups the sessions as SessionRoutes does, in no set order: Model, Provider and ToolCalls
	RouteToolCalls(ctx context.Context, profile string, after time.Time) ([]UsageRow, error)
	// CallRoutes groups the main loop attribution rows of the sessions, those with no task and a model that is not empty, by model and
	// billing provider across base URLs and modes, the most input plus output tokens first: Model, Provider, Input, Output, CacheRead,
	// Reasoning, Estimated, Actual, Sessions with each session counted once, Calls, LastUsed as the latest write of a row, and
	// AverageTokens as the mean of input plus output tokens per attribution row
	CallRoutes(ctx context.Context, profile string, after time.Time) ([]UsageRow, error)
	// TaskRoutes groups the attribution rows with a task of the sessions by model, task and billing provider, the most input plus output
	// tokens first: Model, Task, Provider, Input, Output, CacheRead, Reasoning, Estimated, Sessions with each session counted once, Calls
	// and LastUsed as the latest write of a row. A helper call that named no route reads as the model unknown with an empty provider
	TaskRoutes(ctx context.Context, profile string, after time.Time) ([]UsageRow, error)
	// ToolResults counts the tool results of every visibility in the sessions with the ids, by session id and then by tool name. A tool
	// result is a row with the role tool and a tool name, so a result without a tool name is not counted
	ToolResults(ctx context.Context, ids []string) (map[string]map[string]int64, error)
	// MessageStats counts the messages of every visibility in the sessions with the ids, in all and by role
	MessageStats(ctx context.Context, ids []string) (MessageStats, error)
}

// UsageRow is one row of a dashboard read. Each read states the fields it sets and leaves the others at their zero value, and a read
// that groups by a field sets it on every row.
type UsageRow struct {
	// Day is the calendar day the sessions started on, as YYYY-MM-DD in the local time zone of the process
	Day string
	// Model, Provider and Task are the model, the billing provider and the helper task the row groups by
	Model, Provider, Task string
	// Input, Output, CacheRead, CacheWrite and Reasoning are the token sums
	Input, Output, CacheRead, CacheWrite, Reasoning *int64
	// Estimated and Actual are the estimated and the billed cost in USD, zero where every cost is unset
	Estimated, Actual float64
	// Sessions counts the sessions
	Sessions int64
	// Calls sums the model calls
	Calls *int64
	// ToolCalls sums the tool call counts of the session rows
	ToolCalls *int64
	// LastUsed is the latest start of a session or the latest write of an attribution row, as the read states
	LastUsed time.Time
	// AverageTokens is the mean of input plus output tokens per session or per attribution row, as the read states
	AverageTokens *float64
}

// MessageStats counts the stored messages of some sessions.
type MessageStats struct {
	// Total counts every message, zero over none
	Total int64
	// User, Assistant and Tool count the messages with each role, and are nil over no messages
	User, Assistant, Tool *int64
}
