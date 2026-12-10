package sessions

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// Owner-side coordination operations on async_delegations for post-dispatch completion, delivery claims, and orphan recovery.
// Each method scopes queries by profile, validates identifiers before opening a transaction, and uses authority.LedgerPatience bounds.

// asyncColumns lists the async_delegations columns in scanAsync order.
const asyncColumns = `delegation_id, profile, origin_session, origin_ui_session_id, COALESCE(parent_session_id, ''), origin_session_id, state,
	dispatched_at, completed_at, updated_at, task_json, event_json, result_json, record_json, delivery_state, delivery_attempts, delivered_at,
	COALESCE(owner, ''), COALESCE(owner_execution_id, ''), COALESCE(delivery_claim, ''), delivery_claimed_at`

// asyncStamp advances updated_at monotonically so compare-and-set checks observe every write even across clock steps.
const asyncStamp = `updated_at = MAX(?, updated_at + 0.000001)`

// asyncOrphanWhere matches finished, pending-delivery delegations with an event that are stale and un-claimed or stale-claimed.
const asyncOrphanWhere = `profile = ? AND state <> 'running' AND delivery_state = 'pending' AND event_json IS NOT NULL AND updated_at < ?
	AND (delivery_claim IS NULL OR delivery_claimed_at < ?)`

// asyncReplayWhere matches finished, pending-delivery delegations with an event for a profile.
const asyncReplayWhere = `profile = ? AND state <> 'running' AND delivery_state = 'pending' AND event_json IS NOT NULL`

// asyncWrite runs fn in a write transaction bounded by authority.LedgerPatience.
func (s *store) asyncWrite(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return s.writeWithin(ctx, authority.LedgerPatience, fn)
}

// asyncRead runs fn on a reader bounded by authority.LedgerPatience, retrying transient I/O errors.
func (s *store) asyncRead(ctx context.Context, fn func(ctx context.Context, db querier) error) error {
	return s.readWithin(ctx, authority.LedgerPatience, func(q querier) error { return fn(ctx, q) })
}

// asyncClock converts t to store seconds, defaulting to now() when t is zero.
func asyncClock(t time.Time) float64 {
	if t.IsZero() {
		return now()
	}
	return seconds(t)
}

// asyncTime converts a nullable SQLite timestamp in seconds to time.Time.
func asyncTime(value sql.NullFloat64) time.Time {
	if !value.Valid {
		return time.Time{}
	}
	return fromSeconds(value.Float64)
}

// asyncJSON encodes v as valid UTF-8 canonical JSON for a ledger column, returning NULL for nil and invalid_params on failure.
func asyncJSON(field string, v any) (sql.NullString, error) {
	if jsonx.KindOf(v) == jsonx.KindNone {
		return sql.NullString{}, nil
	}
	data, err := authority.Canonical(v)
	if err != nil {
		return sql.NullString{}, asyncRefusal(field, err)
	}
	if !utf8.Valid(data) {
		if data, err = jsonx.Dumps(v, jsonx.Style{Compact: true, Sorted: true}); err != nil {
			return sql.NullString{}, asyncRefusal(field, err)
		}
	}
	return sql.NullString{String: string(data), Valid: true}, nil
}

// asyncRecord encodes record for record_json, defaulting nil to "{}".
func asyncRecord(record *jsonx.Object) (string, error) {
	if record == nil {
		return "{}", nil
	}
	text, err := authority.StoredObject(record)
	if err != nil {
		return "", asyncRefusal("record", err)
	}
	return text, nil
}

// asyncRefusal wraps an encoding failure as an invalid_params refusal for field.
func asyncRefusal(field string, err error) error {
	detail := err.Error()
	if refusal, ok := fault.Refused(err); ok {
		detail = refusal.Detail
	}
	return fault.Refuse(fault.ReasonInvalidParams, field, detail)
}

// asyncValue decodes a stored JSON ledger column, returning nil for NULL or ErrCorrupt on invalid JSON.
func asyncValue(id, column string, text sql.NullString) (any, error) {
	if !text.Valid {
		return nil, nil
	}
	value, err := jsonx.DecodeLoose([]byte(text.String))
	if err != nil {
		return nil, &fault.StoreError{Kind: fault.ErrCorrupt, Text: "The stored " + column + " for background delegation " + id +
			" is not valid JSON, so the delegation cannot be read. Check the session database with Repair in /storage.", Err: err}
	}
	return value, nil
}

// asyncObject decodes a stored JSON object column, returning an empty object for NULL, non-JSON, or non-object values.
func asyncObject(text sql.NullString) *jsonx.Object {
	if !text.Valid {
		return jsonx.NewObject()
	}
	if value, err := jsonx.DecodeLoose([]byte(text.String)); err == nil {
		if object, ok := value.(*jsonx.Object); ok {
			return object
		}
	}
	return jsonx.NewObject()
}

// asyncRow holds raw async_delegations column values before JSON decoding.
type asyncRow struct {
	delegation                    authority.Delegation
	task, event, result, record   sql.NullString
	dispatched, updated           float64
	completed, delivered, claimed sql.NullFloat64
	state, delivery               string
}

// scanAsync scans a row matching asyncColumns.
func scanAsync(scan func(dest ...any) error) (asyncRow, error) {
	var r asyncRow
	d := &r.delegation
	err := scan(&d.ID, &d.Profile, &d.SessionKey, &d.UISession, &d.Parent, &d.OriginSession, &r.state, &r.dispatched, &r.completed, &r.updated,
		&r.task, &r.event, &r.result, &r.record, &r.delivery, &d.Attempts, &r.delivered, &d.Owner, &d.Execution, &d.Claim, &r.claimed)
	if err != nil {
		return r, err
	}
	d.State, d.Delivery = authority.DelegationState(r.state), authority.DeliveryState(r.delivery)
	d.Dispatched, d.Updated = fromSeconds(r.dispatched), fromSeconds(r.updated)
	d.Completed, d.Delivered, d.Claimed = asyncTime(r.completed), asyncTime(r.delivered), asyncTime(r.claimed)
	d.Record = asyncObject(r.record)
	return r, nil
}

// row decodes asyncRow into an authority.Delegation, returning ErrCorrupt on invalid JSON.
func (r asyncRow) row() (authority.Delegation, error) {
	d := r.delegation
	var err error
	if d.Task, err = asyncValue(d.ID, "task", r.task); err != nil {
		return d, err
	}
	if d.Event, err = asyncValue(d.ID, "event", r.event); err != nil {
		return d, err
	}
	d.Result, err = asyncValue(d.ID, "result", r.result)
	return d, err
}

// finished converts asyncRow into an authority.Delegation with task and result coerced to JSON objects.
func (r asyncRow) finished() authority.Delegation {
	d := r.delegation
	d.Task, d.Result = asyncObject(r.task), asyncObject(r.result)
	if event, err := asyncValue(d.ID, "event", r.event); err == nil {
		d.Event = event
	}
	return d
}

// queryAsync executes query and decodes all matching asyncColumns rows.
func queryAsync(ctx context.Context, q querier, query string, args ...any) ([]authority.Delegation, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []authority.Delegation
	for rows.Next() {
		r, err := scanAsync(rows.Scan)
		if err != nil {
			return nil, err
		}
		d, err := r.row()
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// asyncPending holds a pending completion candidate before age filtering and event decoding.
type asyncPending struct {
	id         string
	event      sql.NullString
	completed  sql.NullFloat64
	dispatched float64
}

// basis returns completion time if non-zero, otherwise dispatch time.
func (u asyncPending) basis() float64 {
	if u.completed.Valid && u.completed.Float64 != 0 {
		return u.completed.Float64
	}
	return u.dispatched
}

// aged reports whether the completion exceeds authority.DelegationReplayMaxAge at timestamp at.
func (u asyncPending) aged(at float64) bool {
	basis := u.basis()
	return basis != 0 && at-basis > authority.DelegationReplayMaxAge.Seconds()
}

// offer decodes the completion's event into an authority.PendingCompletion.
func (u asyncPending) offer() (authority.PendingCompletion, error) {
	event, err := asyncValue(u.id, "event", u.event)
	if err != nil {
		return authority.PendingCompletion{}, err
	}
	return authority.PendingCompletion{ID: u.id, Event: event, Completed: asyncTime(u.completed), Dispatched: fromSeconds(u.dispatched)}, nil
}

// asyncOrphan extends asyncPending with owner, updated timestamp, and delivery attempts.
type asyncOrphan struct {
	asyncPending
	owner    string
	updated  float64
	attempts int
}

// pendingAsync queries pending completion rows (id, event, completed_at, dispatched_at).
func pendingAsync(ctx context.Context, q querier, query string, args ...any) ([]asyncPending, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []asyncPending
	for rows.Next() {
		var u asyncPending
		if err := rows.Scan(&u.id, &u.event, &u.completed, &u.dispatched); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// orphansAsync queries stale pending-delivery delegations for profile ordered by completion time and ID.
func orphansAsync(ctx context.Context, q querier, profile string, at float64) ([]asyncOrphan, error) {
	rows, err := q.QueryContext(ctx, `SELECT delegation_id, event_json, completed_at, dispatched_at, COALESCE(owner, ''), updated_at,
		delivery_attempts FROM async_delegations WHERE `+asyncOrphanWhere+` ORDER BY completed_at, delegation_id`, profile,
		at-authority.DelegationOrphanStale.Seconds(), at-authority.DelegationClaimStale.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []asyncOrphan
	for rows.Next() {
		var u asyncOrphan
		if err := rows.Scan(&u.id, &u.event, &u.completed, &u.dispatched, &u.owner, &u.updated, &u.attempts); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// replayAsync filters out and drops completions older than DelegationReplayMaxAge, returning the remaining completions.
func replayAsync(ctx context.Context, tx *sql.Tx, profile string, units []asyncPending, at float64) ([]authority.PendingCompletion, error) {
	var offered []authority.PendingCompletion
	for _, u := range units {
		if u.aged(at) {
			if _, err := tx.ExecContext(ctx, `UPDATE async_delegations SET delivery_state = 'dropped', delivery_claim = NULL,
				delivery_claimed_at = NULL, `+asyncStamp+` WHERE delegation_id = ? AND profile = ? AND delivery_state = 'pending'`, at, u.id,
				profile); err != nil {
				return nil, err
			}
			log.Warn().Str("delegation", u.id).Str("profile", profile).Dur("age", time.Duration((at-u.basis())*float64(time.Second))).
				Dur("limit", authority.DelegationReplayMaxAge).
				Msg("Background delegation result exceeded the replay age limit, so delivery was dropped while keeping the result readable")
			continue
		}
		completion, err := u.offer()
		if err != nil {
			return nil, err
		}
		offered = append(offered, completion)
	}
	return offered, nil
}

// asyncDropSpent marks a pending delivery as dropped after exhausting delivery attempts.
func asyncDropSpent(ctx context.Context, tx *sql.Tx, profile, delegation string, at float64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE async_delegations SET delivery_state = 'dropped', delivery_claim = NULL, delivery_claimed_at = NULL,
		`+asyncStamp+` WHERE delegation_id = ? AND profile = ? AND delivery_state = 'pending'`, at, delegation, profile); err != nil {
		return err
	}
	asyncSpent(profile, delegation)
	return nil
}

// asyncSpent logs that a delegation exhausted its delivery attempts and was dropped.
func asyncSpent(profile, delegation string) {
	log.Warn().Str("delegation", delegation).Str("profile", profile).Int("attempts", authority.DelegationMaxDeliveries).
		Msg("Background delegation result exhausted its delivery attempts, so delivery was dropped while keeping the result readable")
}

// asyncIdentity validates profile and any field-value pairs before opening a transaction.
func asyncIdentity(profile string, pairs ...string) error {
	if err := authority.Identity("profile", profile); err != nil {
		return err
	}
	for i := 0; i+1 < len(pairs); i += 2 {
		if err := authority.Identity(pairs[i], pairs[i+1]); err != nil {
			return err
		}
	}
	return nil
}

// asyncChanged reports whether result affected exactly one row.
func asyncChanged(result sql.Result) (bool, error) {
	n, err := result.RowsAffected()
	return n == 1, err
}

// DispatchDelegation inserts or replaces a running delegation row in profile, rejecting IDs owned by another profile.
func (c coordination) DispatchDelegation(ctx context.Context, profile string, dispatch authority.DelegationDispatch) error {
	if err := asyncIdentity(profile); err != nil {
		return err
	}
	if err := dispatch.Check(); err != nil {
		return err
	}
	task, err := asyncJSON("task", dispatch.Task)
	if err != nil {
		return err
	}
	record, err := asyncRecord(dispatch.Record)
	if err != nil {
		return err
	}
	dispatched := asyncClock(dispatch.Dispatched)
	return c.s.asyncWrite(ctx, func(tx *sql.Tx) error {
		at := now()
		var held string
		var updated float64
		switch err := tx.QueryRowContext(ctx, `SELECT profile, updated_at FROM async_delegations WHERE delegation_id = ?`, dispatch.ID).
			Scan(&held, &updated); {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		case held != profile:
			return fault.Refuse(fault.ReasonAdmissionConflict, "delegation_id", "delegation id is already used by another profile")
		default:
			// Advance past the prior row's updated_at so readers always see a newer timestamp.
			at = max(at, updated+0.000001)
		}
		_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO async_delegations (delegation_id, profile, origin_session, origin_ui_session_id,
			parent_session_id, origin_session_id, state, dispatched_at, updated_at, task_json, record_json, delivery_state, delivery_attempts, owner)
			VALUES (?, ?, ?, ?, NULLIF(?, ''), ?, 'running', ?, ?, ?, ?, 'pending', 0, NULLIF(?, ''))`, dispatch.ID, profile, dispatch.SessionKey,
			dispatch.UISession, dispatch.Parent, dispatch.OriginSession, dispatched, at, task, record, dispatch.Owner)
		return err
	})
}

// CompleteDelegation records the terminal state, completion time, event, result, and delivery state for a delegation.
func (c coordination) CompleteDelegation(ctx context.Context, profile string, completion authority.DelegationCompletion) error {
	if err := asyncIdentity(profile); err != nil {
		return err
	}
	if err := completion.Check(); err != nil {
		return err
	}
	event, err := asyncJSON("event", completion.Event)
	if err != nil {
		return err
	}
	result, err := asyncJSON("result", completion.Result)
	if err != nil {
		return err
	}
	completed := asyncClock(completion.Completed)
	return c.s.asyncWrite(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE async_delegations SET state = ?, completed_at = ?, event_json = ?, result_json = ?, delivery_state = ?,
			`+asyncStamp+` WHERE delegation_id = ? AND profile = ?`, string(completion.State), completed, event, result,
			string(completion.Deliver()), now(), completion.ID, profile)
		return err
	})
}

// RecordUnitChild merges a finished child entry into a running delegation's partial result list by replacing matching task_index items.
func (c coordination) RecordUnitChild(ctx context.Context, profile, delegation string, entry *jsonx.Object) error {
	if err := asyncIdentity(profile, "delegation_id", delegation); err != nil {
		return err
	}
	if entry == nil {
		return fault.Refuse(fault.ReasonInvalidParams, "entry", "the entry is missing")
	}
	if _, err := asyncJSON("entry", entry); err != nil {
		return err
	}
	return c.s.asyncWrite(ctx, func(tx *sql.Tx) error {
		var stored sql.NullString
		switch err := tx.QueryRowContext(ctx, `SELECT result_json FROM async_delegations
			WHERE delegation_id = ? AND profile = ? AND state = 'running'`, delegation, profile).Scan(&stored); {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		partial, err := asyncValue(delegation, "result", stored)
		if err != nil {
			return err
		}
		var results []any
		if object, ok := partial.(*jsonx.Object); ok {
			results, _ = object.Value("results").([]any)
		}
		index := entry.Value("task_index")
		kept := slices.DeleteFunc(slices.Clone(results), func(item any) bool {
			prior, ok := item.(*jsonx.Object)
			return ok && jsonx.Equal(prior.Value("task_index"), index)
		})
		merged, err := asyncJSON("entry", jsonx.NewObject("results", append(kept, entry.Clone()), "partial", true))
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE async_delegations SET result_json = ?, `+asyncStamp+`
			WHERE delegation_id = ? AND profile = ? AND state = 'running'`, merged, now(), delegation, profile)
		return err
	})
}

// RecoverDelegations runs subagent boot recoveries and transitions unchanged matching delegations to unknown, returning the updated count.
func (c coordination) RecoverDelegations(ctx context.Context, profile string, recoveries []authority.DelegationRecovery,
	subagents []authority.SubagentRecovery, limits *authority.SubagentLimits) (int, error) {
	if err := asyncIdentity(profile); err != nil {
		return 0, err
	}
	type recovery struct {
		authority.DelegationRecovery
		event, result sql.NullString
		completed     float64
	}
	prepared := make([]recovery, 0, len(recoveries))
	for _, r := range recoveries {
		if err := r.Check(); err != nil {
			return 0, err
		}
		event, err := asyncJSON("event", r.Event)
		if err != nil {
			return 0, err
		}
		result, err := asyncJSON("result", r.Result)
		if err != nil {
			return 0, err
		}
		prepared = append(prepared, recovery{DelegationRecovery: r, event: event, result: result, completed: asyncClock(r.Completed)})
	}
	s := c.s
	recovered := 0
	err := s.asyncWrite(ctx, func(tx *sql.Tx) error {
		recovered = 0
		at := now()
		if err := s.recoverSubagents(ctx, tx, profile, subagents, limits, at); err != nil {
			return err
		}
		for _, r := range prepared {
			var state string
			var updated float64
			switch err := tx.QueryRowContext(ctx, `SELECT state, updated_at FROM async_delegations WHERE delegation_id = ? AND profile = ?`, r.ID,
				profile).Scan(&state, &updated); {
			case errors.Is(err, sql.ErrNoRows):
				continue
			case err != nil:
				return err
			}
			if authority.DelegationState(state) != r.ExpectedState || !fromSeconds(updated).Equal(r.ExpectedUpdated) {
				continue
			}
			result, err := tx.ExecContext(ctx, `UPDATE async_delegations SET state = 'unknown', completed_at = ?, event_json = ?, result_json = ?,
				delivery_state = ?, `+asyncStamp+` WHERE delegation_id = ? AND profile = ?`, r.completed, r.event, r.result, string(r.Deliver()), at,
				r.ID, profile)
			if err != nil {
				return err
			}
			one, err := asyncChanged(result)
			if err != nil {
				return err
			}
			if one {
				recovered++
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return recovered, nil
}

// PruneDelegations enforces retention and terminal/pending caps on finished delegations in profile, sparing active auto-resume units
// from retention and terminal pruning while subjecting them to the pending cap.
func (c coordination) PruneDelegations(ctx context.Context, profile string) error {
	if err := asyncIdentity(profile); err != nil {
		return err
	}
	return c.s.asyncWrite(ctx, func(tx *sql.Tx) error {
		cutoff := now() - authority.DelegationRetention.Seconds()
		if _, err := tx.ExecContext(ctx, `DELETE FROM async_delegations WHERE profile = ? AND delivery_state = 'delivered' AND updated_at < ?`+
			keepWaitingUnits, profile, cutoff, profile); err != nil {
			return err
		}
		var terminal int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM async_delegations WHERE profile = ? AND state <> 'running'`+keepWaitingUnits,
			profile, profile).Scan(&terminal); err != nil {
			return err
		}
		if excess := terminal - authority.DelegationMaxTerminal; excess > 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM async_delegations WHERE delegation_id IN (SELECT delegation_id FROM async_delegations
				WHERE profile = ? AND state <> 'running'`+keepWaitingUnits+` ORDER BY CASE delivery_state WHEN 'delivered' THEN 0 ELSE 1 END,
				updated_at, delegation_id LIMIT ?)`, profile, profile, excess); err != nil {
				return err
			}
		}
		var pending int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM async_delegations WHERE profile = ? AND state <> 'running'
			AND delivery_state = 'pending'`, profile).Scan(&pending); err != nil {
			return err
		}
		if excess := pending - authority.DelegationMaxPending; excess > 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM async_delegations WHERE delegation_id IN (SELECT delegation_id FROM async_delegations
				WHERE profile = ? AND state <> 'running' AND delivery_state = 'pending' ORDER BY updated_at, delegation_id LIMIT ?)`, profile,
				excess); err != nil {
				return err
			}
		}
		return nil
	})
}

// TakeReplayable returns pending finished completions for profile, dropping any older than DelegationReplayMaxAge.
func (c coordination) TakeReplayable(ctx context.Context, profile string) ([]authority.PendingCompletion, error) {
	if err := asyncIdentity(profile); err != nil {
		return nil, err
	}
	var offered []authority.PendingCompletion
	err := c.s.asyncWrite(ctx, func(tx *sql.Tx) error {
		at := now()
		units, err := pendingAsync(ctx, tx, `SELECT delegation_id, event_json, completed_at, dispatched_at FROM async_delegations
			WHERE `+asyncReplayWhere+` ORDER BY completed_at, delegation_id`, profile)
		if err != nil {
			return err
		}
		offered, err = replayAsync(ctx, tx, profile, units, at)
		return err
	})
	if err != nil {
		return nil, err
	}
	return offered, nil
}

// SweepOrphans selects orphaned completions for profile, drops exhausted or expired rows, and returns the remaining completions.
func (c coordination) SweepOrphans(ctx context.Context, profile string, sweep authority.OrphanSweep) ([]authority.PendingCompletion, error) {
	if err := asyncIdentity(profile); err != nil {
		return nil, err
	}
	at := asyncClock(sweep.Now)
	var offered []authority.PendingCompletion
	err := c.s.asyncWrite(ctx, func(tx *sql.Tx) error {
		units, err := orphansAsync(ctx, tx, profile, at)
		if err != nil {
			return err
		}
		var kept []asyncPending
		for _, u := range units {
			if !sweep.Selected(u.id, u.owner) {
				continue
			}
			if u.attempts >= authority.DelegationMaxDeliveries {
				if err := asyncDropSpent(ctx, tx, profile, u.id, at); err != nil {
					return err
				}
				continue
			}
			kept = append(kept, u.asyncPending)
		}
		offered, err = replayAsync(ctx, tx, profile, kept, at)
		return err
	})
	if err != nil {
		return nil, err
	}
	return offered, nil
}

// ClaimDelivery attempts to claim an unclaimed or stale-claimed pending completion, returning true for missing rows as well.
func (c coordination) ClaimDelivery(ctx context.Context, profile, delegation, claim string) (bool, error) {
	if err := asyncIdentity(profile, "delegation_id", delegation, "claim_id", claim); err != nil {
		return false, err
	}
	claimed := false
	err := c.s.asyncWrite(ctx, func(tx *sql.Tx) error {
		at := now()
		var found int
		switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM async_delegations WHERE delegation_id = ? AND profile = ?`, delegation, profile).
			Scan(&found); {
		case errors.Is(err, sql.ErrNoRows):
			claimed = true
			return nil
		case err != nil:
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE async_delegations SET delivery_claim = ?, delivery_claimed_at = ?,
			delivery_attempts = delivery_attempts + 1, `+asyncStamp+` WHERE delegation_id = ? AND profile = ? AND delivery_state = 'pending'
			AND (delivery_claim IS NULL OR delivery_claimed_at < ?)`, claim, at, at, delegation, profile, at-authority.DelegationClaimStale.Seconds())
		if err != nil {
			return err
		}
		claimed, err = asyncChanged(result)
		return err
	})
	if err != nil {
		return false, err
	}
	return claimed, nil
}

// ReleaseDelivery releases a held delivery claim, dropping the delivery if delivery_attempts reached DelegationMaxDeliveries.
func (c coordination) ReleaseDelivery(ctx context.Context, profile, delegation, claim string) (bool, error) {
	if err := asyncIdentity(profile, "delegation_id", delegation, "claim_id", claim); err != nil {
		return false, err
	}
	released, spent := false, false
	err := c.s.asyncWrite(ctx, func(tx *sql.Tx) error {
		at := now()
		capped, err := tx.ExecContext(ctx, `UPDATE async_delegations SET delivery_state = 'dropped', delivery_claim = NULL,
			delivery_claimed_at = NULL, `+asyncStamp+` WHERE delegation_id = ? AND profile = ? AND delivery_state = 'pending'
			AND delivery_claim = ? AND delivery_attempts >= ?`, at, delegation, profile, claim, authority.DelegationMaxDeliveries)
		if err != nil {
			return err
		}
		if spent, err = asyncChanged(capped); err != nil || spent {
			released = spent
			return err
		}
		cleared, err := tx.ExecContext(ctx, `UPDATE async_delegations SET delivery_claim = NULL, delivery_claimed_at = NULL, `+asyncStamp+`
			WHERE delegation_id = ? AND profile = ? AND delivery_state = 'pending' AND delivery_claim = ?`, at, delegation, profile, claim)
		if err != nil {
			return err
		}
		released, err = asyncChanged(cleared)
		return err
	})
	if err != nil {
		return false, err
	}
	if spent {
		asyncSpent(profile, delegation)
	}
	return released, nil
}

// DeferDelivery releases claim on a pending completion and refunds one delivery attempt (clamped at zero).
func (c coordination) DeferDelivery(ctx context.Context, profile, delegation, claim string) (bool, error) {
	return c.settleClaim(ctx, profile, delegation, claim, `delivery_attempts = MAX(0, delivery_attempts - 1)`, false)
}

// DropDelivery marks a claimed pending completion as dropped and clears the claim.
func (c coordination) DropDelivery(ctx context.Context, profile, delegation, claim string) (bool, error) {
	return c.settleClaim(ctx, profile, delegation, claim, `delivery_state = 'dropped'`, false)
}

// CompleteDelivery marks a claimed pending completion as delivered, stamps delivered_at, and clears the claim.
func (c coordination) CompleteDelivery(ctx context.Context, profile, delegation, claim string) (bool, error) {
	return c.settleClaim(ctx, profile, delegation, claim, `delivery_state = 'delivered', delivered_at = ?`, true)
}

// settleClaim clears the active delivery claim and applies sets in one write, returning whether the row matched.
func (c coordination) settleClaim(ctx context.Context, profile, delegation, claim, sets string, timed bool) (bool, error) {
	if err := asyncIdentity(profile, "delegation_id", delegation, "claim_id", claim); err != nil {
		return false, err
	}
	settledClaim := false
	err := c.s.asyncWrite(ctx, func(tx *sql.Tx) error {
		at := now()
		var args []any
		if timed {
			args = append(args, at)
		}
		args = append(args, at, delegation, profile, claim)
		result, err := tx.ExecContext(ctx, `UPDATE async_delegations SET `+sets+`, delivery_claim = NULL, delivery_claimed_at = NULL, `+asyncStamp+`
			WHERE delegation_id = ? AND profile = ? AND delivery_state = 'pending' AND delivery_claim = ?`, args...)
		if err != nil {
			return err
		}
		settledClaim, err = asyncChanged(result)
		return err
	})
	if err != nil {
		return false, err
	}
	return settledClaim, nil
}

// MarkDelivered unconditionally marks a non-delivered delegation as delivered without checking or clearing delivery_claim.
func (c coordination) MarkDelivered(ctx context.Context, profile, delegation string) (bool, error) {
	if err := asyncIdentity(profile, "delegation_id", delegation); err != nil {
		return false, err
	}
	marked := false
	err := c.s.asyncWrite(ctx, func(tx *sql.Tx) error {
		at := now()
		result, err := tx.ExecContext(ctx, `UPDATE async_delegations SET delivery_state = 'delivered', delivered_at = ?, `+asyncStamp+`
			WHERE delegation_id = ? AND profile = ? AND delivery_state <> 'delivered'`, at, at, delegation, profile)
		if err != nil {
			return err
		}
		marked, err = asyncChanged(result)
		return err
	})
	if err != nil {
		return false, err
	}
	return marked, nil
}

// ReopenCompletion returns a delivered completion with an event back to pending, dropping exhausted or expired completions instead.
func (c coordination) ReopenCompletion(ctx context.Context, profile, delegation string) (*authority.PendingCompletion, error) {
	if err := asyncIdentity(profile, "delegation_id", delegation); err != nil {
		return nil, err
	}
	var reopened *authority.PendingCompletion
	spent := false
	err := c.s.asyncWrite(ctx, func(tx *sql.Tx) error {
		reopened, spent = nil, false
		at := now()
		exhausted, err := tx.ExecContext(ctx, `UPDATE async_delegations SET delivery_state = 'dropped', `+asyncStamp+`
			WHERE delegation_id = ? AND profile = ? AND delivery_state = 'delivered' AND delivery_attempts >= ?`, at, delegation, profile,
			authority.DelegationMaxDeliveries)
		if err != nil {
			return err
		}
		if spent, err = asyncChanged(exhausted); err != nil || spent {
			return err
		}
		pending, err := tx.ExecContext(ctx, `UPDATE async_delegations SET delivery_state = 'pending', delivered_at = NULL, `+asyncStamp+`
			WHERE delegation_id = ? AND profile = ? AND delivery_state = 'delivered' AND event_json IS NOT NULL`, at, delegation, profile)
		if err != nil {
			return err
		}
		if one, err := asyncChanged(pending); err != nil || !one {
			return err
		}
		units, err := pendingAsync(ctx, tx, `SELECT delegation_id, event_json, completed_at, dispatched_at FROM async_delegations
			WHERE delegation_id = ? AND profile = ?`, delegation, profile)
		if err != nil {
			return err
		}
		offered, err := replayAsync(ctx, tx, profile, units, at)
		if err != nil || len(offered) == 0 {
			return err
		}
		reopened = &offered[0]
		return nil
	})
	if err != nil {
		return nil, err
	}
	if spent {
		asyncSpent(profile, delegation)
	}
	return reopened, nil
}

// DeleteDelegation deletes a delegation row regardless of state.
func (c coordination) DeleteDelegation(ctx context.Context, profile, delegation string) error {
	if err := asyncIdentity(profile, "delegation_id", delegation); err != nil {
		return err
	}
	return c.s.asyncWrite(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM async_delegations WHERE delegation_id = ? AND profile = ?`, delegation, profile)
		return err
	})
}

// asyncUnchanged reports whether the delegation row still matches expected updated_at.
func asyncUnchanged(ctx context.Context, tx *sql.Tx, profile, delegation string, expected time.Time) (bool, error) {
	var updated float64
	switch err := tx.QueryRowContext(ctx, `SELECT updated_at FROM async_delegations WHERE delegation_id = ? AND profile = ?`, delegation,
		profile).Scan(&updated); {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, err
	}
	return fromSeconds(updated).Equal(expected), nil
}

// ReviseDelegation updates record_json while updated_at equals expected, returning false if missing or modified.
func (c coordination) ReviseDelegation(ctx context.Context, profile, delegation string, record *jsonx.Object, expected time.Time) (bool, error) {
	if err := asyncIdentity(profile, "delegation_id", delegation); err != nil {
		return false, err
	}
	text, err := asyncRecord(record)
	if err != nil {
		return false, err
	}
	revised := false
	err = c.s.asyncWrite(ctx, func(tx *sql.Tx) error {
		revised = false
		unchanged, err := asyncUnchanged(ctx, tx, profile, delegation, expected)
		if err != nil || !unchanged {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE async_delegations SET record_json = ?, `+asyncStamp+` WHERE delegation_id = ? AND profile = ?`,
			text, now(), delegation, profile)
		if err != nil {
			return err
		}
		revised, err = asyncChanged(result)
		return err
	})
	if err != nil {
		return false, err
	}
	return revised, nil
}

// ForgetDelegation deletes a delegation row while updated_at equals expected.
func (c coordination) ForgetDelegation(ctx context.Context, profile, delegation string, expected time.Time) (bool, error) {
	if err := asyncIdentity(profile, "delegation_id", delegation); err != nil {
		return false, err
	}
	forgotten := false
	err := c.s.asyncWrite(ctx, func(tx *sql.Tx) error {
		forgotten = false
		unchanged, err := asyncUnchanged(ctx, tx, profile, delegation, expected)
		if err != nil || !unchanged {
			return err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM async_delegations WHERE delegation_id = ? AND profile = ?`, delegation, profile)
		if err != nil {
			return err
		}
		forgotten, err = asyncChanged(result)
		return err
	})
	if err != nil {
		return false, err
	}
	return forgotten, nil
}

// MoveDelegations moves all delegation rows from one profile to another, returning the moved count.
func (c coordination) MoveDelegations(ctx context.Context, from, to string) (int, error) {
	if err := asyncIdentity(from, "profile", to); err != nil {
		return 0, err
	}
	if from == to {
		return 0, nil
	}
	moved := 0
	err := c.s.asyncWrite(ctx, func(tx *sql.Tx) error {
		var err error
		moved, err = moveDelegations(ctx, tx, from, to)
		return err
	})
	if err != nil {
		return 0, err
	}
	return moved, nil
}

// moveDelegations updates delegation profile ownership within an existing write transaction.
func moveDelegations(ctx context.Context, tx *sql.Tx, old, renamed string) (int, error) {
	result, err := tx.ExecContext(ctx, `UPDATE async_delegations SET profile = ?, `+asyncStamp+` WHERE profile = ?`, renamed, now(), old)
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	return int(n), err
}

// clearDelegations deletes all delegation rows for profile within an existing write transaction.
func clearDelegations(ctx context.Context, tx *sql.Tx, profile string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM async_delegations WHERE profile = ?`, profile)
	return err
}

// Delegation returns the delegation row for profile and ID, or nil if not found.
func (c coordination) Delegation(ctx context.Context, profile, delegation string) (*authority.Delegation, error) {
	if err := asyncIdentity(profile, "delegation_id", delegation); err != nil {
		return nil, err
	}
	var found []authority.Delegation
	err := c.s.asyncRead(ctx, func(ctx context.Context, db querier) error {
		var err error
		found, err = queryAsync(ctx, db, `SELECT `+asyncColumns+` FROM async_delegations WHERE delegation_id = ? AND profile = ?`, delegation,
			profile)
		return err
	})
	if err != nil || len(found) == 0 {
		return nil, err
	}
	if err := found[0].Check(); err != nil {
		return nil, &fault.StoreError{Kind: fault.ErrCorrupt, Text: "Background delegation " + delegation + " is stored in a corrupt " +
			"state and cannot be read. Check the session database with Repair in /storage.", Err: err}
	}
	return &found[0], nil
}

// Delegations returns all delegation rows for profile ordered by dispatch time and ID.
func (c coordination) Delegations(ctx context.Context, profile string) ([]authority.Delegation, error) {
	if err := asyncIdentity(profile); err != nil {
		return nil, err
	}
	var out []authority.Delegation
	err := c.s.asyncRead(ctx, func(ctx context.Context, db querier) error {
		var err error
		out, err = queryAsync(ctx, db, `SELECT `+asyncColumns+` FROM async_delegations WHERE profile = ? ORDER BY dispatched_at, delegation_id`,
			profile)
		return err
	})
	return out, err
}

// DelegationProfiles returns sorted distinct profiles present in async_delegations.
func (c coordination) DelegationProfiles(ctx context.Context) ([]string, error) {
	var out []string
	err := c.s.asyncRead(ctx, func(ctx context.Context, db querier) error {
		rows, err := db.QueryContext(ctx, `SELECT DISTINCT profile FROM async_delegations ORDER BY profile`)
		if err != nil {
			return err
		}
		out, err = collect(rows)
		return err
	})
	return out, err
}

// InflightDelegations returns running delegations for profile ordered by dispatch time and ID.
func (c coordination) InflightDelegations(ctx context.Context, profile string) ([]authority.Delegation, error) {
	if err := asyncIdentity(profile); err != nil {
		return nil, err
	}
	var out []authority.Delegation
	err := c.s.asyncRead(ctx, func(ctx context.Context, db querier) error {
		var err error
		out, err = queryAsync(ctx, db, `SELECT `+asyncColumns+` FROM async_delegations WHERE profile = ? AND state = 'running'
			ORDER BY dispatched_at, delegation_id`, profile)
		return err
	})
	return out, err
}

// FinishedDelegations returns recent finished delegations matching query's UISession or Parent selectors.
func (c coordination) FinishedDelegations(ctx context.Context, profile string, query authority.FinishedQuery) ([]authority.Delegation, error) {
	if err := asyncIdentity(profile); err != nil {
		return nil, err
	}
	var selectors []string
	args := []any{profile}
	if query.UISession != "" {
		selectors, args = append(selectors, "origin_ui_session_id = ?"), append(args, query.UISession)
	}
	if query.Parent != "" {
		selectors, args = append(selectors, "parent_session_id = ?"), append(args, query.Parent)
	}
	if len(selectors) == 0 {
		return nil, nil
	}
	args = append(args, asyncClock(query.Now)-authority.DelegationFailureWindow.Seconds(), query.Most())
	var out []authority.Delegation
	err := c.s.asyncRead(ctx, func(ctx context.Context, db querier) error {
		out = nil
		rows, err := db.QueryContext(ctx, `SELECT `+asyncColumns+` FROM async_delegations WHERE profile = ? AND (`+strings.Join(selectors, " OR ")+`)
			AND state <> 'running' AND completed_at >= ? ORDER BY completed_at DESC, delegation_id DESC LIMIT ?`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanAsync(rows.Scan)
			if err != nil {
				return err
			}
			out = append(out, r.finished())
		}
		return rows.Err()
	})
	return out, err
}

// HasReplayable reports whether profile has any finished pending-delivery delegation with an event.
func (c coordination) HasReplayable(ctx context.Context, profile string) (bool, error) {
	if err := asyncIdentity(profile); err != nil {
		return false, err
	}
	found := false
	err := c.s.asyncRead(ctx, func(ctx context.Context, db querier) error {
		var one int
		err := db.QueryRowContext(ctx, `SELECT 1 FROM async_delegations WHERE `+asyncReplayWhere+` LIMIT 1`, profile).Scan(&one)
		found = err == nil
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	return found, err
}

// OrphanOwners returns sorted distinct owners of orphan candidates for profile at time at.
func (c coordination) OrphanOwners(ctx context.Context, profile string, at time.Time) ([]string, error) {
	if err := asyncIdentity(profile); err != nil {
		return nil, err
	}
	clock := asyncClock(at)
	var out []string
	err := c.s.asyncRead(ctx, func(ctx context.Context, db querier) error {
		rows, err := db.QueryContext(ctx, `SELECT DISTINCT COALESCE(owner, '') FROM async_delegations WHERE `+asyncOrphanWhere+` ORDER BY 1`,
			profile, clock-authority.DelegationOrphanStale.Seconds(), clock-authority.DelegationClaimStale.Seconds())
		if err != nil {
			return err
		}
		out, err = collect(rows)
		return err
	})
	return out, err
}

// Orphans returns stale pending-delivery delegations for profile at time at.
func (c coordination) Orphans(ctx context.Context, profile string, at time.Time) ([]authority.OrphanCompletion, error) {
	if err := asyncIdentity(profile); err != nil {
		return nil, err
	}
	clock := asyncClock(at)
	var out []authority.OrphanCompletion
	err := c.s.asyncRead(ctx, func(ctx context.Context, db querier) error {
		units, err := orphansAsync(ctx, db, profile, clock)
		if err != nil {
			return err
		}
		out = make([]authority.OrphanCompletion, 0, len(units))
		for _, u := range units {
			out = append(out, authority.OrphanCompletion{ID: u.id, Owner: u.owner, Updated: fromSeconds(u.updated)})
		}
		return nil
	})
	return out, err
}

// OrphanOffers previews the completions that SweepOrphans would return without dropping exhausted or expired rows.
func (c coordination) OrphanOffers(ctx context.Context, profile string, sweep authority.OrphanSweep) ([]authority.PendingCompletion, error) {
	if err := asyncIdentity(profile); err != nil {
		return nil, err
	}
	at := asyncClock(sweep.Now)
	var out []authority.PendingCompletion
	err := c.s.asyncRead(ctx, func(ctx context.Context, db querier) error {
		out = nil
		units, err := orphansAsync(ctx, db, profile, at)
		if err != nil {
			return err
		}
		for _, u := range units {
			if !sweep.Selected(u.id, u.owner) || u.attempts >= authority.DelegationMaxDeliveries || u.aged(at) {
				continue
			}
			completion, err := u.offer()
			if err != nil {
				return err
			}
			out = append(out, completion)
		}
		return nil
	})
	return out, err
}

// AdmittedCompletion previews the completion ReopenCompletion would reopen without modifying the row.
func (c coordination) AdmittedCompletion(ctx context.Context, profile, delegation string) (*authority.PendingCompletion, error) {
	if err := asyncIdentity(profile, "delegation_id", delegation); err != nil {
		return nil, err
	}
	var admitted *authority.PendingCompletion
	err := c.s.asyncRead(ctx, func(ctx context.Context, db querier) error {
		admitted = nil
		u := asyncPending{id: delegation}
		var attempts int
		switch err := db.QueryRowContext(ctx, `SELECT event_json, completed_at, dispatched_at, delivery_attempts FROM async_delegations
			WHERE delegation_id = ? AND profile = ? AND delivery_state = 'delivered' AND event_json IS NOT NULL`, delegation, profile).
			Scan(&u.event, &u.completed, &u.dispatched, &attempts); {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		if attempts >= authority.DelegationMaxDeliveries || u.aged(now()) {
			return nil
		}
		completion, err := u.offer()
		if err != nil {
			return err
		}
		admitted = &completion
		return nil
	})
	if err != nil {
		return nil, err
	}
	return admitted, nil
}
