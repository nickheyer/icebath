package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"errors"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// usageUpsert adds one usage report to the usage row for its session, model, billing provider, base URL, billing mode and helper task. A
// report with a cost status or a cost source replaces the stored value, and an empty value keeps the stored value
const usageUpsert = `INSERT INTO session_model_usage (session_id, model, billing_provider, billing_base_url, billing_mode, task,
	api_call_count, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, estimated_cost_usd, actual_cost_usd,
	cost_status, cost_source, unpriced_calls, included_calls, first_seen, last_seen)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?)
	ON CONFLICT (session_id, model, billing_provider, billing_base_url, billing_mode, task) DO UPDATE SET
	api_call_count = api_call_count + excluded.api_call_count, input_tokens = input_tokens + excluded.input_tokens,
	output_tokens = output_tokens + excluded.output_tokens, cache_read_tokens = cache_read_tokens + excluded.cache_read_tokens,
	cache_write_tokens = cache_write_tokens + excluded.cache_write_tokens, reasoning_tokens = reasoning_tokens + excluded.reasoning_tokens,
	estimated_cost_usd = estimated_cost_usd + excluded.estimated_cost_usd, actual_cost_usd = actual_cost_usd + excluded.actual_cost_usd,
	cost_status = COALESCE(excluded.cost_status, cost_status), cost_source = COALESCE(excluded.cost_source, cost_source),
	unpriced_calls = unpriced_calls + excluded.unpriced_calls, included_calls = included_calls + excluded.included_calls,
	last_seen = excluded.last_seen`

// billedRoute returns the billing provider, base URL and billing mode of the usage row that records a main loop call, from the route that
// served the call and the session route with its mode. A call billed to a provider of its own, or to the session provider at another base
// URL, keeps its own provider, base URL and mode. Every other call takes the session provider and base URL, and its own mode or else the
// session billing mode, because the session mode belongs to that route
func billedRoute(route sessions.BillingRoute, provider, base, mode string) (string, string, string) {
	if route.Provider != "" && (route.Provider != provider || route.BaseURL != base) {
		return route.Provider, route.BaseURL, route.Mode
	}
	return provider, base, cmp.Or(route.Mode, mode)
}

// usageCounts returns the statement that writes the counters, costs and route of one usage delta onto the session row, with its
// parameters numbered: 1 to 5 the input, output, cache read, cache write and reasoning tokens, 6 the estimate, 7 the billed cost or NULL,
// 8 to 10 the cost status, cost source and pricing version, 11 to 14 the billing provider, base URL, mode and model to fill while unset, 15
// the calls and 16 the session. Without absolute the counters, the calls, the estimate and a billed cost add to the stored ones, and with
// absolute they replace them. A billed cost of NULL keeps the stored one, an empty status, source or version keeps the stored one, and an
// empty route value fills nothing, while a model of empty text fills an unset model with empty text
func usageCounts(absolute bool) string {
	set := func(column, value string) string {
		if absolute {
			return column + " = " + value
		}
		return column + " = " + column + " + " + value
	}
	estimated, actual := "estimated_cost_usd = COALESCE(estimated_cost_usd, 0) + ?6", "COALESCE(actual_cost_usd, 0) + ?7"
	if absolute {
		estimated, actual = "estimated_cost_usd = ?6", "?7"
	}
	return `UPDATE sessions SET ` + set("input_tokens", "?1") + `, ` + set("output_tokens", "?2") + `, ` + set("cache_read_tokens", "?3") + `, ` +
		set("cache_write_tokens", "?4") + `, ` + set("reasoning_tokens", "?5") + `, ` + estimated + `,
		actual_cost_usd = CASE WHEN ?7 IS NULL THEN actual_cost_usd ELSE ` + actual + ` END,
		cost_status = COALESCE(NULLIF(?8, ''), cost_status), cost_source = COALESCE(NULLIF(?9, ''), cost_source),
		pricing_version = COALESCE(NULLIF(?10, ''), pricing_version), billing_provider = COALESCE(billing_provider, NULLIF(?11, '')),
		billing_base_url = COALESCE(billing_base_url, NULLIF(?12, '')), billing_mode = COALESCE(billing_mode, NULLIF(?13, '')),
		model = COALESCE(model, ?14), ` + set("api_call_count", "?15") + ` WHERE id = ?16`
}

// usageAdds and usageSets are the statements of usageCounts that add a delta and that replace the counters with an absolute report
var usageAdds, usageSets = usageCounts(false), usageCounts(true)

// applyUsage applies one usage delta to the session in the caller's write: the one write of the main loop accounting, which the store's own
// usage verbs and the receipt operation usage.main share. The counters, the calls and the estimate add, or with absolute take the delta's
// values, and a billed cost the delta carries adds, or with absolute replaces the stored one. A cost status, cost source and pricing
// version the delta carries replace the stored ones. When the delta accounts usage (sessions.UsageDelta.Accounts), the session's billing
// provider, base URL, mode and model fill only while unset, except that the first accounted main loop delta replaces the session's model
// and route: the session has counted no call yet, the delta has no task, names a model and a provider, and either differs from the
// session's. That replacement takes the delta's provider, base URL and mode, an empty one storing none. A clock the delta carries replaces
// the stored prompt cache clock. Without absolute, a delta with usage (sessions.UsageDelta.HasUsage) then adds to its attribution row: a
// main loop delta takes the route fields it lacks from the session row as the write left it (billedRoute) and the session's model, unknown
// when the session has none, while a delta with a task keeps its own route and an unknown model when it names none. A session the store
// does not have is sessions.ErrNotFound
func applyUsage(ctx context.Context, tx *sql.Tx, id string, delta sessions.UsageDelta, absolute bool) error {
	var route sessions.BillingRoute
	if delta.Route != nil {
		route = *delta.Route
	}
	var model, provider sql.NullString
	var calls int64
	err := tx.QueryRowContext(ctx, `SELECT model, billing_provider, api_call_count FROM sessions WHERE id = ?`, id).Scan(&model, &provider, &calls)
	if errors.Is(err, sql.ErrNoRows) {
		return sessions.ErrNotFound
	}
	if err != nil {
		return err
	}
	accounts := delta.Accounts()
	if delta.Task == "" && calls == 0 && accounts && route.Model != "" && route.Provider != "" &&
		(route.Model != model.String || route.Provider != provider.String) {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET model = ?1, billing_provider = ?2, billing_base_url = NULLIF(?3, ''),
			billing_mode = NULLIF(?4, '') WHERE id = ?5`, route.Model, route.Provider, route.BaseURL, route.Mode, id); err != nil {
			return err
		}
	}
	// The route a delta that accounts no usage carries fills nothing on the session row
	var fillProvider, fillBase, fillMode string
	var fillModel any
	if accounts {
		fillProvider, fillBase, fillMode = route.Provider, route.BaseURL, route.Mode
		if route.HasModel {
			fillModel = route.Model
		}
	}
	var billed any
	if delta.Actual != nil {
		billed = *delta.Actual
	}
	statement, t := usageAdds, delta.Tokens
	if absolute {
		statement = usageSets
	}
	if _, err := tx.ExecContext(ctx, statement, t.Input, t.Output, t.CacheRead, t.CacheWrite, t.Reasoning, delta.Estimated, billed,
		delta.CostStatus, delta.CostSource, delta.PricingVersion, fillProvider, fillBase, fillMode, fillModel, delta.Calls, id); err != nil {
		return err
	}
	if delta.Clock != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET prompt_cache_clock = ? WHERE id = ?`, delta.Clock, id); err != nil {
			return err
		}
	}
	if absolute || !delta.HasUsage() {
		return nil
	}
	row := usageRow{model: route.Model, provider: route.Provider, base: route.BaseURL, mode: route.Mode, task: delta.Task, tokens: t,
		calls: delta.Calls, estimated: delta.Estimated, status: delta.CostStatus, source: delta.CostSource}
	if delta.Actual != nil {
		row.actual = *delta.Actual
	}
	if delta.Task == "" {
		var base, mode sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT model, billing_provider, billing_base_url, billing_mode FROM sessions WHERE id = ?`, id).
			Scan(&model, &provider, &base, &mode); err != nil {
			return err
		}
		row.provider, row.base, row.mode = billedRoute(route, provider.String, base.String, mode.String)
		row.model = cmp.Or(route.Model, model.String)
	}
	row.model = cmp.Or(row.model, "unknown")
	return attribute(ctx, tx, id, row)
}

// usageRow is one usage report as its attribution row keys and counts it
type usageRow struct {
	// model, provider, base, mode and task key the row
	model, provider, base, mode, task string
	tokens                            sessions.TokenCounts
	calls                             int64
	estimated, actual                 float64
	// status and source are the cost status and the cost source of the report, empty when it carries none
	status, source string
}

// attribute adds the report to its attribution row in the caller's write and stamps the row's last use, making the row at its first use
// when the session has none of its key. The calls of a report whose cost status is unknown also count as unpriced, and those of an included
// report as covered by a subscription. A cost status or cost source the report carries replaces the stored one
func attribute(ctx context.Context, tx *sql.Tx, id string, row usageRow) error {
	t := row.tokens
	unpriced, included := priced(&sessionsv1.Usage{Input: t.Input, Output: t.Output, CacheRead: t.CacheRead, CacheWrite: t.CacheWrite,
		Reasoning: t.Reasoning, ApiCalls: row.calls, CostStatus: row.status})
	at := now()
	_, err := tx.ExecContext(ctx, usageUpsert, id, row.model, row.provider, row.base, row.mode, row.task, row.calls, t.Input, t.Output,
		t.CacheRead, t.CacheWrite, t.Reasoning, row.estimated, row.actual, row.status, row.source, unpriced, included, at, at)
	return err
}

// attributeAuxiliary records the usage of a helper call under task in the caller's write, the body the store's helper usage and the
// receipt operation usage.auxiliary share: only the attribution row keyed by the call's model, unknown when empty, its provider and base URL,
// an empty mode and the task adds the counters, the calls and the costs and stamps its last use. The session's counters, costs and route
// stay as they are, and the row never takes the route of the session's own turns
func attributeAuxiliary(ctx context.Context, tx *sql.Tx, id, task string, call sessions.AuxiliaryCall) error {
	return attribute(ctx, tx, id, usageRow{model: cmp.Or(call.Model, "unknown"), provider: call.Provider, base: call.BaseURL, task: task,
		tokens: call.Tokens, calls: call.Calls, estimated: call.Estimated, actual: call.Actual, status: call.CostStatus, source: call.CostSource})
}

// replaceBillingRoute replaces the billing provider and base URL of the session in the caller's write, whatever they were, an empty value
// storing none, and its billing mode when mode is not nil, an empty mode storing none. The model, the settings and the stored prompt stay as
// they are, and a session the store does not have is left as it is. The store's own route verb and session.billing_route share it
func replaceBillingRoute(ctx context.Context, q querier, id, provider, base string, mode *string) error {
	var given any
	if mode != nil {
		given = *mode
	}
	_, err := q.ExecContext(ctx, `UPDATE sessions SET billing_provider = NULLIF(?1, ''), billing_base_url = NULLIF(?2, ''),
		billing_mode = CASE WHEN ?3 IS NULL THEN billing_mode ELSE NULLIF(?3, '') END WHERE id = ?4`, provider, base, given, id)
	return err
}

// archivedRows counts the rows of a session that a compaction, a micro compaction or a tool result prune folded away, inactive and
// compacted, which only grows and is the context generation of the session's prompt cache clock
const archivedRows = `SELECT COUNT(*) FROM messages WHERE session_id = ? AND active = 0 AND compacted = 1`

// stampClock returns the prompt cache clock the session stores for the clock a usage report carries. A clock that reads as a JSON object
// gets the session's context generation (archivedRows) under generation, in the place the key has or else last, and comes back as compact
// JSON with its keys in their order and every character past ASCII escaped. Any other clock is stored as sent, as valid UTF-8 text
func stampClock(ctx context.Context, q querier, id, clock string) (string, error) {
	value, err := jsonx.DecodeLoose([]byte(clock))
	event, object := value.(*jsonx.Object)
	if err != nil || !object {
		return authority.StoredText(clock), nil
	}
	var generation int64
	if err := q.QueryRowContext(ctx, archivedRows, id).Scan(&generation); err != nil {
		return "", err
	}
	event.Set("generation", generation)
	data, err := jsonx.Dumps(event, jsonx.Style{Compact: true})
	if err != nil {
		return authority.StoredText(clock), nil
	}
	return string(data), nil
}
