package sessions

import (
	"context"
	"math"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// Usage is the token and cost accounting of the store: per call deltas queued onto the session row and its attribution rows, helper
// usage kept off the session counters, the stored billing route, and the reads that status, the usage dashboard and the insights report
// use.
//
// Main loop accounting. A caller queues one UsageDelta per model call with QueueUsage and drains the queue with FlushUsage. The queue and
// its writer belong to the store, not to the caller: deltas apply in queue order, the writer may merge adjacent deltas of one session
// when UsageDelta.Merge merges them, which equals applying them one after the other, and a delta whose apply fails is logged and dropped,
// so accounting never fails a turn. A delta the writer could not start because another writer of this process held the store goes back
// to the front of the queue with every delta after it, in order. LetGo and the store's close stop the writer, wait for it up to ten
// seconds and apply what is left on the caller. The exact readers drain the queue first, waiting at most UsageFlushWait or until their
// context ends, and then read: Records.Get, Records.List, Records.Bare, Listing.Routed, the reads of one value of the session settings,
// the writes that replace the session model or settings, SetBillingRoute, RecentRoute and CacheClock. UsageTotals, UsageByTask,
// CacheGeneration, the other session lists and every Analytics read never drain.
//
// Applying one delta. First, in a write of its own, the row guard: a missing session row is made with the delta's Source, unknown
// without one, under the delta's Profile; a row the guard made with the source unknown takes a real Source; a deleted session is never
// made again, so the apply fails and the delta is dropped. Then one write: the counters and the call count add; Estimated adds; Actual
// adds only when the delta carries it; a carried cost status, cost source and pricing version replace the stored ones. When the delta
// accounts usage (see Accounts), the session's billing provider, base URL, mode and model fill only while unset, except that the first
// accounted main loop delta replaces the session's model and route: the session has counted no call yet, the delta has no task, names a
// model and a provider, and either differs from the session's. A carried Clock replaces the stored prompt cache clock. When the delta
// has usage (see HasUsage), the attribution row keyed by model, provider, base URL, mode and task adds the same counters, calls and
// costs and stamps its last use; a main loop delta takes a route field it lacks from the session row, the model as unknown and the
// others as empty text when the session has none. An attribution row also counts the calls of a delta whose cost status is unknown as
// unpriced, and those of one whose cost status is included as covered by a subscription.
//
// A delta's Task names a route of the turn, such as the voice mode model: its calls count in the session counters and land in their own
// attribution row, which never becomes the recent route and which UsageByTask sums.
type Usage interface {
	// QueueUsage hands one delta of the session to the store's usage writer and returns without waiting for the database. A delta that
	// Validate refuses, and an empty id, are refused with the reason invalid_params and never queued. After the store's close stopped the
	// writer, the delta applies at once and its failure is returned. After LetGo, which lets the file go and opens the one at the path on
	// its next use, the next delta starts a new writer
	QueueUsage(ctx context.Context, id string, delta UsageDelta) error
	// FlushUsage waits until every delta queued before the call is applied and reports true, or reports false when timeout passes or ctx
	// ends first. While the writer runs only it applies deltas, so the order holds, and with no live writer FlushUsage applies what is
	// queued itself, whatever the timeout. It never fails
	FlushUsage(ctx context.Context, timeout time.Duration) bool
	// AuxiliaryUsage records the usage of a helper call, such as vision, compression, a title or a background review, under task. An
	// empty id or task does nothing. In one write a missing session row is made with the source unknown under call.Profile, a deleted
	// session is refused with *fault.Retired, and the attribution row keyed by the call's model (unknown when empty), provider, base URL,
	// an empty mode and task adds the counters, calls and costs and stamps its last use. The session counters, its costs and its recent
	// route stay as they are
	AuxiliaryUsage(ctx context.Context, id, task string, call AuxiliaryCall) error
	// SetBillingRoute drains the usage queue, then replaces the session's billing provider and base URL whatever they were, and its
	// billing mode when mode is not nil. The model, the settings and the stored prompt stay as they are, and an unknown session is left
	// unknown without an error. Later deltas fill the route only while unset, so a set route stays once usage is accounted, while the
	// first accounted delta replaces a route set before any accounted usage
	SetBillingRoute(ctx context.Context, id, provider, baseURL string, mode *string) error
	// RecentRoute drains the usage queue, then returns the newest main loop attribution row of the session: no task, a model other than
	// unknown and a provider, the newest last use first and, on a tie, the row made later. It returns nil when the session has none
	RecentRoute(ctx context.Context, id string) (*RouteUsage, error)
	// UsageTotals sums the root sessions, those with no parent, that the query selects, in one read without draining the queue
	UsageTotals(ctx context.Context, query UsageTotalsQuery) (UsageTotals, error)
	// UsageByTask sums the attribution rows with a task, per task, over the session's lineage: the session and the sessions it continues
	// after compression, at most 100 and safe against a cycle, up to the first session of its conversation, which counts, so a branch, a
	// subagent, a fork and a spawned session sum their own. Main loop rows never count, an empty id reads as an empty map, and the queue is
	// not drained first
	UsageByTask(ctx context.Context, id string) (map[string]TaskUsage, error)
	// CacheClock drains the usage queue, then reads the session's prompt cache clock in one read. It returns nil for an unknown session.
	// The read is advisory: a store failure returns its error, and the clock's reader reports it as storage_unavailable rather than
	// failing the turn
	CacheClock(ctx context.Context, id string) (*CacheClock, error)
	// CacheGeneration counts the rows of the session that a compaction, a micro compaction or a tool result prune folded away: inactive
	// and compacted, while a rewound row does not count. Every committed rewrite of what the model reads folds at least one row and none
	// comes back, so the count only grows and survives restarts, and a compaction that continues in a new session moves to a new id
	// instead. It is 0 for an unknown session, and the queue is not drained first
	CacheGeneration(ctx context.Context, id string) (int64, error)
}

// UsageFlushWait is how long an exact reader waits for the usage writer before it reads the committed totals, which then lack the deltas
// still queued.
const UsageFlushWait = 5 * time.Second

// TokenCounts is one bundle of token counters, each zero or more.
type TokenCounts struct {
	Input, Output, CacheRead, CacheWrite, Reasoning int64
}

// Validate refuses a counter below zero with the reason invalid_params, naming the counter's stored column.
func (t TokenCounts) Validate() error {
	for _, counter := range []struct {
		field string
		value int64
	}{{"input_tokens", t.Input}, {"output_tokens", t.Output}, {"cache_read_tokens", t.CacheRead}, {"cache_write_tokens", t.CacheWrite},
		{"reasoning_tokens", t.Reasoning}} {
		if counter.value < 0 {
			return fault.Refuse(fault.ReasonInvalidParams, counter.field, "a token count is never below zero")
		}
	}
	return nil
}

// Any reports whether a counter is above zero.
func (t TokenCounts) Any() bool {
	return t.Input > 0 || t.Output > 0 || t.CacheRead > 0 || t.CacheWrite > 0 || t.Reasoning > 0
}

// Plus returns both bundles added counter by counter.
func (t TokenCounts) Plus(other TokenCounts) TokenCounts {
	return TokenCounts{Input: t.Input + other.Input, Output: t.Output + other.Output, CacheRead: t.CacheRead + other.CacheRead,
		CacheWrite: t.CacheWrite + other.CacheWrite, Reasoning: t.Reasoning + other.Reasoning}
}

// BillingRoute is the billing identity of one serving route, which with the task keys an attribution row.
type BillingRoute struct {
	// Model is the model that served the calls, and HasModel reports whether the route names one. A route without a model leaves the
	// session's model alone and its attribution row takes the session's model, unknown when the session has none. A route with an empty
	// model fills an unset session model with empty text, and its attribution row also takes the session's model. A route read back
	// always names a model
	Model    string
	HasModel bool
	// Provider, BaseURL and Mode bill the calls. An empty value names none: it fills nothing on the session row, and an empty base URL
	// or mode keys the same attribution row as an unset one
	Provider, BaseURL, Mode string
}

// UsageDelta is the accounting of one model call, or of adjacent calls that UsageDelta.Merge merged: counters and costs to add, the route
// that served the calls, what the row guard needs, the route of the turn and the prompt cache event.
type UsageDelta struct {
	Tokens TokenCounts
	// Calls is how many model calls the delta counts
	Calls int64
	// Estimated is the estimated cost in USD, which adds to the stored estimate
	Estimated float64
	// Actual is the cost in USD that the provider billed, nil when the calls carry no billed figure, which keeps the stored one as it is
	Actual *float64
	// CostStatus, CostSource and PricingVersion say how the cost was known, where it came from and which price list priced it. An empty
	// value keeps the stored one
	CostStatus, CostSource, PricingVersion string
	// Route is the route that served the calls, nil when the delta names none
	Route *BillingRoute
	// Source is the session's real source, which a row the guard makes takes, and empty when the caller does not know it, which makes
	// the row's source unknown. Profile is the profile the guard makes a missing row under
	Source, Profile string
	// Task names a route of the turn, such as the voice mode model, and is empty for the main loop
	Task string
	// Clock is the JSON text of the call's prompt cache event, which replaces the session's stored clock. Empty keeps the stored clock
	Clock string
}

// Validate refuses a delta with a counter or a call count below zero, or with a cost that is not a finite number, with the reason
// invalid_params.
func (d UsageDelta) Validate() error {
	if err := d.Tokens.Validate(); err != nil {
		return err
	}
	if d.Calls < 0 {
		return fault.Refuse(fault.ReasonInvalidParams, "api_call_count", "a call count is never below zero")
	}
	if !finite(d.Estimated) {
		return fault.Refuse(fault.ReasonInvalidParams, "estimated_cost_usd", "a cost is a finite number")
	}
	if d.Actual != nil && !finite(*d.Actual) {
		return fault.Refuse(fault.ReasonInvalidParams, "actual_cost_usd", "a cost is a finite number")
	}
	return nil
}

// HasUsage reports whether the delta has usage, which an attribution row records: a counter, a call or an estimate other than zero. A
// billed cost alone is not usage.
func (d UsageDelta) HasUsage() bool {
	return d.Tokens.Any() || d.Calls != 0 || d.Estimated != 0
}

// Accounts reports whether the delta accounts usage, which fills the session's route: it has usage, or a billed cost other than zero.
func (d UsageDelta) Accounts() bool {
	return d.HasUsage() || d.Actual != nil && *d.Actual != 0
}

// Merge returns the delta followed by next as one delta, and false when applying the merge would differ from applying the two in turn.
// Two deltas merge when they name the same route, cost status, cost source, pricing version, source, profile, task and prompt cache
// clock, so two deltas that carry different clocks apply one after the other and the later clock is the stored one. Two deltas also stay
// apart when one has usage (HasUsage) and the other has none, or when their sum has none while they have it, because an attribution row
// counts only a delta with usage, and when their sum accounts no usage (Accounts) while one of them does, because only a delta that
// accounts usage fills the session's route. The counters, the calls and the estimates add, and the billed costs add when next carries
// one, so a merge of deltas that carry none carries none. The caller merges only adjacent deltas of one session.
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
	// Estimates of opposite sign can sum to none, and the merge would then leave out the attribution row the two deltas make
	if merged.HasUsage() != d.HasUsage() {
		return UsageDelta{}, false
	}
	// Billed costs of opposite sign can sum to none, and a merge of two deltas without usage would then fill no route where each of them
	// fills the session's route
	if merged.Accounts() != (d.Accounts() || next.Accounts()) {
		return UsageDelta{}, false
	}
	return merged, true
}

// route returns the route the delta names, the zero route when it names none, which keys the same rows as a route with no fields
func (d UsageDelta) route() BillingRoute {
	if d.Route == nil {
		return BillingRoute{}
	}
	return *d.Route
}

// AuxiliaryCall is the usage of a helper call, or of several that one write records, which AuxiliaryUsage keeps off the session's own
// counters.
type AuxiliaryCall struct {
	// Model, Provider and BaseURL served the calls. The attribution row keeps an empty model as unknown and an empty provider or base URL
	// as empty text, and never takes the route of the session's own turns
	Model, Provider, BaseURL string
	Tokens                   TokenCounts
	// Calls is how many calls the usage counts, one for a single call
	Calls int64
	// Estimated and Actual are the estimated and the billed cost in USD
	Estimated, Actual float64
	// CostStatus and CostSource say how the cost was known and where it came from. Empty values keep the stored ones
	CostStatus, CostSource string
	// Profile is the profile a missing session row is made under
	Profile string
}

// Validate refuses a call with a counter or a call count below zero, or with a cost that is not a finite number, with the reason
// invalid_params.
func (c AuxiliaryCall) Validate() error {
	if err := c.Tokens.Validate(); err != nil {
		return err
	}
	if c.Calls < 0 {
		return fault.Refuse(fault.ReasonInvalidParams, "api_call_count", "a call count is never below zero")
	}
	if !finite(c.Estimated) {
		return fault.Refuse(fault.ReasonInvalidParams, "estimated_cost_usd", "a cost is a finite number")
	}
	if !finite(c.Actual) {
		return fault.Refuse(fault.ReasonInvalidParams, "actual_cost_usd", "a cost is a finite number")
	}
	return nil
}

// RouteUsage is one main loop attribution row as RecentRoute reads it back: its route, which always names a model, and the calls it
// counted.
type RouteUsage struct {
	Route BillingRoute
	Calls int64
}

// UsageTotalsQuery selects the root sessions that UsageTotals sums. Child sessions never count.
type UsageTotalsQuery struct {
	// Profile keeps the sessions of one profile, every profile when empty
	Profile string
	// MinMessages is the fewest messages a session needs to count. Upstream counts sessions with one message or more, and zero counts
	// empty sessions too
	MinMessages int64
	// Archived counts archived sessions too
	Archived bool
}

// Validate refuses a query whose message floor is below zero with the reason invalid_params.
func (q UsageTotalsQuery) Validate() error {
	if q.MinMessages < 0 {
		return fault.Refuse(fault.ReasonInvalidParams, "min_message_count", "a message count is never below zero")
	}
	return nil
}

// UsageTotals is what UsageTotals sums: input plus output tokens, and per session the billed cost when it has one, else the estimate.
type UsageTotals struct {
	Tokens int64
	Cost   float64
}

// TaskUsage is the helper usage of one task summed over a session's lineage: the calls, the counters and the estimated and billed costs
// in USD.
type TaskUsage struct {
	Task              string
	Calls             int64
	Tokens            TokenCounts
	Estimated, Actual float64
}

// CacheClock is a session's prompt cache clock as one read serves it.
type CacheClock struct {
	// Text is the stored JSON text of the newest prompt cache event, empty when none was ever stored
	Text string
	// LastAssistant is the resume fallback for a session with no stored clock: the time of the newest active assistant message, only
	// while the session's cache read plus cache write tokens are above zero, and zero otherwise
	LastAssistant time.Time
	// Generation is the session's context generation as CacheGeneration counts it
	Generation int64
}

// finite reports whether f is neither NaN nor an infinity
func finite(f float64) bool {
	return !math.IsNaN(f) && !math.IsInf(f, 0)
}
