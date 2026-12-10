package sessions

import (
	"context"
	"time"
)

// Analytics provides read-only usage queries for the usage dashboard and insights report without draining the usage queue.
// Token and call sums over empty sets return nil, cost sums return 0, counts return 0, and averages return nil.
//
// Dashboard queries filter sessions by profile (or all profiles if empty) starting strictly after the given time.
// Insights queries include sessions starting at or after the window start matching the requested source (surface or fallback source).
type Analytics interface {
	// DailyUsage groups sessions by local start date (oldest first), setting Day, Input, Output, CacheRead, Reasoning, Estimated, Actual, Sessions, and Calls.
	DailyUsage(ctx context.Context, profile string, after time.Time) ([]UsageRow, error)
	// ModelUsage groups sessions with a non-nil model by model name (descending input+output tokens), setting Model, Input, Output, Estimated, Sessions, and Calls.
	ModelUsage(ctx context.Context, profile string, after time.Time) ([]UsageRow, error)
	// UsageSummary aggregates matching sessions into a single row (filtered to non-empty models when modelRows is true), setting Input, Output, CacheRead, Reasoning, Estimated, Actual, Sessions, and Calls.
	UsageSummary(ctx context.Context, profile string, after time.Time, modelRows bool) (UsageRow, error)
	// SessionRoutes groups sessions with non-empty models by model and billing provider (descending input+output tokens), setting Model, Provider, Input, Output, CacheRead, Reasoning, Estimated, Actual, Sessions, Calls, ToolCalls, LastUsed, and AverageTokens.
	SessionRoutes(ctx context.Context, profile string, after time.Time) ([]UsageRow, error)
	// RouteToolCalls groups sessions like SessionRoutes in unspecified order, setting Model, Provider, and ToolCalls.
	RouteToolCalls(ctx context.Context, profile string, after time.Time) ([]UsageRow, error)
	// CallRoutes groups main-loop attribution rows (empty task, non-empty model) by model and billing provider (descending input+output tokens), setting Model, Provider, Input, Output, CacheRead, Reasoning, Estimated, Actual, Sessions, Calls, LastUsed, and AverageTokens.
	CallRoutes(ctx context.Context, profile string, after time.Time) ([]UsageRow, error)
	// TaskRoutes groups task attribution rows by model, task, and billing provider (descending input+output tokens), defaulting unrouted calls to model "unknown" and empty provider.
	TaskRoutes(ctx context.Context, profile string, after time.Time) ([]UsageRow, error)
	// ToolResults counts tool-role messages with a non-empty tool name across all visibilities, keyed by session ID and tool name.
	ToolResults(ctx context.Context, ids []string) (map[string]map[string]int64, error)
	// MessageStats counts all stored messages across all visibilities for the given session IDs, in total and by role.
	MessageStats(ctx context.Context, ids []string) (MessageStats, error)
}

// UsageRow contains aggregated metrics for a dashboard query. Fields not populated by a query remain at their zero value.
type UsageRow struct {
	// Day is the local session start date formatted as YYYY-MM-DD.
	Day string
	// Model, Provider, and Task are the grouping keys.
	Model, Provider, Task string
	// Input, Output, CacheRead, CacheWrite, and Reasoning are summed token counts.
	Input, Output, CacheRead, CacheWrite, Reasoning *int64
	// Estimated and Actual are summed costs in USD (0 when unset).
	Estimated, Actual float64
	// Sessions is the distinct session count.
	Sessions int64
	// Calls is the summed model API call count.
	Calls *int64
	// ToolCalls is the summed session tool call count.
	ToolCalls *int64
	// LastUsed is the latest session start time or attribution write time.
	LastUsed time.Time
	// AverageTokens is the mean input plus output tokens per session or attribution row.
	AverageTokens *float64
}

// MessageStats contains message counts for a set of sessions.
type MessageStats struct {
	// Total is the total message count (0 when empty).
	Total int64
	// User, Assistant, and Tool are counts by role (nil when Total is 0).
	User, Assistant, Tool *int64
}
