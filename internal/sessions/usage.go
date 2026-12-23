package sessions

import (
	"context"
	"math"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// Usage tracks token and cost accounting per session and attribution route.
//
// Main-loop deltas are queued asynchronously via QueueUsage and applied in order (merging adjacent compatible deltas via
// UsageDelta.Merge). Failed writes are logged and dropped. Exact readers (Records.Get/List/Bare, Listing.Routed, settings reads/writes,
// SetBillingRoute, RecentRoute, CacheClock) drain the queue up to UsageFlushWait before reading, while summary/analytics queries do not.
//
// Auxiliary helper calls are recorded via AuxiliaryUsage into attribution rows only, leaving session counters and recent route untouched.
type Usage interface {
	// QueueUsage enqueues a usage delta for id without waiting for persistence (applying synchronously if the writer is closed). Rejects
	// empty IDs or invalid deltas with invalid_params.
	QueueUsage(ctx context.Context, id string, delta UsageDelta) error
	// FlushUsage blocks until all previously queued deltas are applied, returning false if timeout or ctx expires first.
	FlushUsage(ctx context.Context, timeout time.Duration) bool
	// AuxiliaryUsage records helper call usage (vision, compression, titles, etc.) under task without altering session counters, costs,
	// or recent route. Returns *fault.Retired for deleted sessions.
	AuxiliaryUsage(ctx context.Context, id, task string, call AuxiliaryCall) error
	// SetBillingRoute drains the usage queue and updates the session's billing provider, base URL, and optional mode without modifying
	// model, settings, or stored prompt.
	SetBillingRoute(ctx context.Context, id, provider, baseURL string, mode *string) error
	// RecentRoute drains the usage queue and returns the most recently used main-loop attribution row (non-empty provider and known model)
	// for id, or nil if none exists.
	RecentRoute(ctx context.Context, id string) (*RouteUsage, error)
	// UsageTotals sums token counts and costs across root sessions matching query without draining the usage queue.
	UsageTotals(ctx context.Context, query UsageTotalsQuery) (UsageTotals, error)
	// UsageByTask sums task-scoped attribution rows across id's compression lineage (up to 100 steps, cycle-safe) without draining the
	// queue.
	UsageByTask(ctx context.Context, id string) (map[string]TaskUsage, error)
	// CacheClock drains the usage queue and returns id's prompt cache clock, or nil if unknown.
	CacheClock(ctx context.Context, id string) (*CacheClock, error)
	// CacheGeneration counts compaction-folded (non-rewound) rows in id without draining the queue.
	CacheGeneration(ctx context.Context, id string) (int64, error)
}

// UsageFlushWait is the maximum duration exact readers wait for the usage queue to drain before reading committed state.
const UsageFlushWait = 5 * time.Second

// TokenCounts holds non-negative token counters for a call or aggregate.
type TokenCounts struct {
	Input, Output, CacheRead, CacheWrite, Reasoning int64
}

// Validate rejects negative token counts with invalid_params naming the offending column.
func (t TokenCounts) Validate() error {
	for _, counter := range []struct {
		field string
		value int64
	}{{"input_tokens", t.Input}, {"output_tokens", t.Output}, {"cache_read_tokens", t.CacheRead}, {"cache_write_tokens", t.CacheWrite},
		{"reasoning_tokens", t.Reasoning}} {
		if counter.value < 0 {
			return fault.Refuse(fault.ReasonInvalidParams, counter.field, "token count cannot be negative")
		}
	}
	return nil
}

// Any reports whether any token counter is positive.
func (t TokenCounts) Any() bool {
	return t.Input > 0 || t.Output > 0 || t.CacheRead > 0 || t.CacheWrite > 0 || t.Reasoning > 0
}

// Plus returns the element-wise sum of t and other.
func (t TokenCounts) Plus(other TokenCounts) TokenCounts {
	return TokenCounts{Input: t.Input + other.Input, Output: t.Output + other.Output, CacheRead: t.CacheRead + other.CacheRead,
		CacheWrite: t.CacheWrite + other.CacheWrite, Reasoning: t.Reasoning + other.Reasoning}
}

// BillingRoute identifies the serving model, provider, base URL, and billing mode for an attribution row.
type BillingRoute struct {
	// Model is the serving model name when HasModel is true.
	Model    string
	HasModel bool
	// Provider, BaseURL, and Mode identify billing dimensions (empty values leave session fields unset and normalize attribution keys).
	Provider, BaseURL, Mode string
}

// UsageDelta represents token, call, cost, route, and cache-clock updates from a single model call (or merged adjacent calls).
type UsageDelta struct {
	Tokens TokenCounts
	// Calls is the API call count added by this delta.
	Calls int64
	// Estimated is the estimated cost in USD added to the session total.
	Estimated float64
	// Actual is the provider-billed cost in USD added to the session total when non-nil.
	Actual *float64
	// CostStatus, CostSource, and PricingVersion update cost metadata when non-empty.
	CostStatus, CostSource, PricingVersion string
	// Route identifies the serving route, or nil if unspecified.
	Route *BillingRoute
	// Source and Profile are used when creating a missing session row.
	Source, Profile string
	// Task identifies a non-main-loop turn route (e.g., voice mode), or empty on the main loop.
	Task string
	// Clock is the serialized prompt cache event replacing the stored clock when non-empty.
	Clock string
}

// Validate rejects negative counters/calls or non-finite costs with invalid_params.
func (d UsageDelta) Validate() error {
	if err := d.Tokens.Validate(); err != nil {
		return err
	}
	if d.Calls < 0 {
		return fault.Refuse(fault.ReasonInvalidParams, "api_call_count", "call count cannot be negative")
	}
	if !finite(d.Estimated) {
		return fault.Refuse(fault.ReasonInvalidParams, "estimated_cost_usd", "cost must be a finite number")
	}
	if d.Actual != nil && !finite(*d.Actual) {
		return fault.Refuse(fault.ReasonInvalidParams, "actual_cost_usd", "cost must be a finite number")
	}
	return nil
}

// HasUsage reports whether d includes token, call, or non-zero estimated-cost usage recorded in attribution rows.
func (d UsageDelta) HasUsage() bool {
	return d.Tokens.Any() || d.Calls != 0 || d.Estimated != 0
}

// Accounts reports whether d includes usage or a non-zero billed cost that populates the session route.
func (d UsageDelta) Accounts() bool {
	return d.HasUsage() || d.Actual != nil && *d.Actual != 0
}

// Merge combines d and next if they share identical route, cost metadata, source, profile, task, clock, and usage/accounting predicates.
// Returns false if merging would alter attribution or route-filling behavior (for example, canceling estimates or billed costs).
func (d UsageDelta) Merge(next UsageDelta) (UsageDelta, bool) {
	if d.route() != next.route() || d.CostStatus != next.CostStatus || d.CostSource != next.CostSource ||
		d.PricingVersion != next.PricingVersion || d.Source != next.Source || d.Profile != next.Profile || d.Task != next.Task ||
		d.Clock != next.Clock || d.HasUsage() != next.HasUsage() {
		return UsageDelta{}, false
	}
	merged := d
	merged.Tokens, merged.Calls, merged.Estimated = d.Tokens.Plus(next.Tokens), d.Calls+next.Calls, d.Estimated+next.Estimated
	if next.Actual != nil {
		billed := *next.Actual
		if d.Actual != nil {
			billed += *d.Actual
		}
		merged.Actual = &billed
	}
	// Do not merge if opposite-sign estimates cancel out and would skip the attribution row.
	if merged.HasUsage() != d.HasUsage() {
		return UsageDelta{}, false
	}
	// Do not merge if opposite-sign billed costs cancel out and would skip filling the session route.
	if merged.Accounts() != (d.Accounts() || next.Accounts()) {
		return UsageDelta{}, false
	}
	return merged, true
}

func (d UsageDelta) route() BillingRoute {
	if d.Route == nil {
		return BillingRoute{}
	}
	return *d.Route
}

// AuxiliaryCall records helper-model usage tracked outside the session's main counters.
type AuxiliaryCall struct {
	// Model, Provider, and BaseURL identify the helper route (empty Model defaults to "unknown" in attribution rows).
	Model, Provider, BaseURL string
	Tokens                   TokenCounts
	Calls                    int64
	Estimated, Actual        float64
	CostStatus, CostSource   string
	Profile                  string
}

// Validate rejects negative counters/calls or non-finite costs with invalid_params.
func (c AuxiliaryCall) Validate() error {
	if err := c.Tokens.Validate(); err != nil {
		return err
	}
	if c.Calls < 0 {
		return fault.Refuse(fault.ReasonInvalidParams, "api_call_count", "call count cannot be negative")
	}
	if !finite(c.Estimated) {
		return fault.Refuse(fault.ReasonInvalidParams, "estimated_cost_usd", "cost must be a finite number")
	}
	if !finite(c.Actual) {
		return fault.Refuse(fault.ReasonInvalidParams, "actual_cost_usd", "cost must be a finite number")
	}
	return nil
}

// RouteUsage pairs a main-loop BillingRoute with its recorded call count.
type RouteUsage struct {
	Route BillingRoute
	Calls int64
}

// UsageTotalsQuery filters root sessions summed by UsageTotals.
type UsageTotalsQuery struct {
	Profile     string
	MinMessages int64
	Archived    bool
}

// Validate rejects negative MinMessages with invalid_params.
func (q UsageTotalsQuery) Validate() error {
	if q.MinMessages < 0 {
		return fault.Refuse(fault.ReasonInvalidParams, "min_message_count", "message count cannot be negative")
	}
	return nil
}

// UsageTotals stores aggregate input+output tokens and costs (actual when available, otherwise estimated) across matched root sessions.
type UsageTotals struct {
	Tokens int64
	Cost   float64
}

// TaskUsage stores aggregate calls, tokens, and costs for an auxiliary or turn-scoped task across a lineage.
type TaskUsage struct {
	Task              string
	Calls             int64
	Tokens            TokenCounts
	Estimated, Actual float64
}

// CacheClock stores a session's stored prompt cache clock, fallback assistant timestamp, and compaction generation.
type CacheClock struct {
	// Text is the latest stored prompt cache event JSON, or empty if unset.
	Text string
	// LastAssistant is the latest active assistant timestamp when Text is empty and cache tokens are positive.
	LastAssistant time.Time
	// Generation is the compaction generation from CacheGeneration.
	Generation int64
}

func finite(f float64) bool {
	return !math.IsNaN(f) && !math.IsInf(f, 0)
}
