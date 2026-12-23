package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// usageUpsert accumulates a usage report into session_model_usage, replacing non-empty cost_status and cost_source values.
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

// billedRoute resolves the billing provider, base URL, and mode for a main-loop call. Calls using a distinct provider or base URL keep
// their own route; others inherit the session's provider and base URL and fall back to the session's billing mode.
func billedRoute(route sessions.BillingRoute, provider, base, mode string) (string, string, string) {
	if route.Provider != "" && (route.Provider != provider || route.BaseURL != base) {
		return route.Provider, route.BaseURL, route.Mode
	}
	return provider, base, cmp.Or(route.Mode, mode)
}

// usageCounts builds the UPDATE statement to add (absolute=false) or set (absolute=true) token, cost, call, and unset route columns on a
// session row. Parameters: ?1-?5 tokens, ?6 estimated cost, ?7 actual cost (nullable), ?8-?10 cost_status/cost_source/pricing_version,
// ?11-?14 provider/base_url/mode/model, ?15 calls, ?16 session id.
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

// usageAdds and usageSets return the UPDATE statements for relative and absolute usage updates, built once on first use.
var (
	usageAdds = sync.OnceValue(func() string { return usageCounts(false) })
	usageSets = sync.OnceValue(func() string { return usageCounts(true) })
)

// applyUsage updates session counters, costs, prompt cache clock, and session_model_usage attribution inside tx. For the first accounted
// main-loop call (calls==0, no task, non-empty model and provider), it replaces the session's model and route if different; otherwise it
// only fills unset route fields. Non-absolute deltas with usage also upsert an attribution row. Returns sessions.ErrNotFound if missing.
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
	// Non-accounting deltas leave the session route fields unchanged.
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
	statement, t := usageAdds(), delta.Tokens
	if absolute {
		statement = usageSets()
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

// usageRow represents one usage attribution entry.
type usageRow struct {
	// model, provider, base, mode, and task form the primary key.
	model, provider, base, mode, task string
	tokens                            sessions.TokenCounts
	calls                             int64
	estimated, actual                 float64
	// status and source hold optional cost metadata for the report.
	status, source string
}

// attribute upserts a usageRow into session_model_usage, classifying unknown-cost calls as unpriced and included calls as subscription-covered.
func attribute(ctx context.Context, tx *sql.Tx, id string, row usageRow) error {
	t := row.tokens
	unpriced, included := priced(&sessionsv1.Usage{Input: t.Input, Output: t.Output, CacheRead: t.CacheRead, CacheWrite: t.CacheWrite,
		Reasoning: t.Reasoning, ApiCalls: row.calls, CostStatus: row.status})
	at := now()
	_, err := tx.ExecContext(ctx, usageUpsert, id, row.model, row.provider, row.base, row.mode, row.task, row.calls, t.Input, t.Output,
		t.CacheRead, t.CacheWrite, t.Reasoning, row.estimated, row.actual, row.status, row.source, unpriced, included, at, at)
	return err
}

// attributeAuxiliary records helper call usage under task in session_model_usage without modifying session-level counters or routing.
func attributeAuxiliary(ctx context.Context, tx *sql.Tx, id, task string, call sessions.AuxiliaryCall) error {
	return attribute(ctx, tx, id, usageRow{model: cmp.Or(call.Model, "unknown"), provider: call.Provider, base: call.BaseURL, task: task,
		tokens: call.Tokens, calls: call.Calls, estimated: call.Estimated, actual: call.Actual, status: call.CostStatus, source: call.CostSource})
}

// replaceBillingRoute updates billing_provider, billing_base_url, and optionally billing_mode on a session row without modifying other fields.
func replaceBillingRoute(ctx context.Context, q querier, id, provider, base string, mode *string) error {
	var given any
	if mode != nil {
		given = *mode
	}
	_, err := q.ExecContext(ctx, `UPDATE sessions SET billing_provider = NULLIF(?1, ''), billing_base_url = NULLIF(?2, ''),
		billing_mode = CASE WHEN ?3 IS NULL THEN billing_mode ELSE NULLIF(?3, '') END WHERE id = ?4`, provider, base, given, id)
	return err
}

// archivedRows counts inactive compacted messages for a session, used as the prompt cache context generation.
const archivedRows = `SELECT COUNT(*) FROM messages WHERE session_id = ? AND active = 0 AND compacted = 1`

// stampClock injects the session's context generation into JSON-object prompt cache clocks; non-JSON clocks are sanitized to valid UTF-8.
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
