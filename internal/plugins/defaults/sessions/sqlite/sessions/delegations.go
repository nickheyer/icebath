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

// The owner side of the delegation ledger in async_delegations: the verbs of authority.Coordination that the process running a
// background unit, and every process that delivers or sweeps its result, call once the execution that dispatched the unit has ended.
// Each verb sees only the rows of its profile, checks its profile, delegation id and claim id before it opens a transaction, writes
// within authority.LedgerPatience and reads within the same bound. A delegation id names one row across every profile.

// asyncColumns lists the columns of an async_delegations row in the order scanAsync reads them
const asyncColumns = `delegation_id, profile, origin_session, origin_ui_session_id, COALESCE(parent_session_id, ''), origin_session_id, state,
	dispatched_at, completed_at, updated_at, task_json, event_json, result_json, record_json, delivery_state, delivery_attempts, delivered_at,
	COALESCE(owner, ''), COALESCE(owner_execution_id, ''), COALESCE(delivery_claim, ''), delivery_claimed_at`

// asyncStamp sets updated_at to the time it is given, or just past the stored time when that is not earlier, so every write moves the
// time that the compare-and-set verbs read, also when the clock stepped back or two writes read the same clock
const asyncStamp = `updated_at = MAX(?, updated_at + 0.000001)`

// asyncOrphanWhere is the condition of an orphan candidate, with the profile, the time before which its last update lies and the time
// before which its claim was taken: a finished row with a pending delivery and an event, with no claim or a stale claim
const asyncOrphanWhere = `profile = ? AND state <> 'running' AND delivery_state = 'pending' AND event_json IS NOT NULL AND updated_at < ?
	AND (delivery_claim IS NULL OR delivery_claimed_at < ?)`

// asyncReplayWhere is the condition of a completion that a start offers again, with the profile: a finished row with a pending delivery
// and an event
const asyncReplayWhere = `profile = ? AND state <> 'running' AND delivery_state = 'pending' AND event_json IS NOT NULL`

// asyncWrite runs fn in one write transaction that waits at most authority.LedgerPatience for the store
func (s *store) asyncWrite(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return s.writeWithin(ctx, authority.LedgerPatience, fn)
}

// asyncRead runs fn on one reader of the store within authority.LedgerPatience, as readWithin gives it: the wait for a free reader and
// the wait for another process's lock share that bound. A disk I/O error runs fn again and every failure comes back as the store's
// error for it, structural damage latched, so fn sets every answer it gives from the start
func (s *store) asyncRead(ctx context.Context, fn func(ctx context.Context, db querier) error) error {
	return s.readWithin(ctx, authority.LedgerPatience, func(q querier) error { return fn(ctx, q) })
}

// asyncClock returns the time in the seconds the store keeps, and the clock of the store for the zero time
func asyncClock(t time.Time) float64 {
	if t.IsZero() {
		return now()
	}
	return seconds(t)
}

// asyncTime returns the stored time, and the zero time for NULL
func asyncTime(value sql.NullFloat64) time.Time {
	if !value.Valid {
		return time.Time{}
	}
	return fromSeconds(value.Float64)
}

// asyncJSON returns v as a ledger column stores it, and NULL for nil: the canonical encoding in valid UTF-8, with every character past
// ASCII written as a \u escape when the canonical text has a lone surrogate. A value with no JSON form, NaN and the infinities included,
// is an invalid_params refusal for field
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

// asyncRecord returns the record_json a record stores: the record in the form authority.StoredObject gives, and an empty object for
// nil. A record with no JSON form is an invalid_params refusal for field record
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

// asyncRefusal returns the invalid_params refusal for field, with the detail of the encoding failure err
func asyncRefusal(field string, err error) error {
	detail := err.Error()
	if refusal, ok := fault.Refused(err); ok {
		detail = refusal.Detail
	}
	return fault.Refuse(fault.ReasonInvalidParams, field, detail)
}

// asyncValue returns the value that a ledger column of the unit stores, and nil for NULL. Stored text that does not read back as JSON is
// a store failure
func asyncValue(id, column string, text sql.NullString) (any, error) {
	if !text.Valid {
		return nil, nil
	}
	value, err := jsonx.DecodeLoose([]byte(text.String))
	if err != nil {
		return nil, &fault.StoreError{Kind: fault.ErrCorrupt, Text: "The " + column + " stored for the background delegation " + id +
			" is not JSON, so the delegation could not be read. Check the session database with Repair in /storage.", Err: err}
	}
	return value, nil
}

// asyncObject returns the object that a ledger column stores: an empty object for NULL, for text that is not JSON and for a value that
// is not an object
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

// asyncRow is an async_delegations row as scanAsync reads it, with its task, event and result still as stored text
type asyncRow struct {
	delegation                    authority.Delegation
	task, event, result, record   sql.NullString
	dispatched, updated           float64
	completed, delivered, claimed sql.NullFloat64
	state, delivery               string
}

// scanAsync reads one row of asyncColumns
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

// row returns the ledger row with its task, event and result decoded, each nil when the row stores none. A stored value that does not
// read back as JSON is a store failure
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

// finished returns the ledger row with its task and result as objects, the way FinishedDelegations answers them, and its event decoded
// when it reads back as JSON, nil otherwise
func (r asyncRow) finished() authority.Delegation {
	d := r.delegation
	d.Task, d.Result = asyncObject(r.task), asyncObject(r.result)
	if event, err := asyncValue(d.ID, "event", r.event); err == nil {
		d.Event = event
	}
	return d
}

// queryAsync runs a query over asyncColumns and returns its rows decoded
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

// asyncPending is a completion that a replay offers or drops: the id, the stored event, and the completion and dispatch times of its row
type asyncPending struct {
	id         string
	event      sql.NullString
	completed  sql.NullFloat64
	dispatched float64
}

// basis returns the time the age of the completion counts from: its completion time, or its dispatch time when it has none
func (u asyncPending) basis() float64 {
	if u.completed.Valid && u.completed.Float64 != 0 {
		return u.completed.Float64
	}
	return u.dispatched
}

// aged reports whether the completion is older than authority.DelegationReplayMaxAge at the time given. A completion with no time to
// count from is never too old
func (u asyncPending) aged(at float64) bool {
	basis := u.basis()
	return basis != 0 && at-basis > authority.DelegationReplayMaxAge.Seconds()
}

// offer returns the completion to offer, its event decoded
func (u asyncPending) offer() (authority.PendingCompletion, error) {
	event, err := asyncValue(u.id, "event", u.event)
	if err != nil {
		return authority.PendingCompletion{}, err
	}
	return authority.PendingCompletion{ID: u.id, Event: event, Completed: asyncTime(u.completed), Dispatched: fromSeconds(u.dispatched)}, nil
}

// asyncOrphan is an orphan candidate: the completion with the owner of its row, empty for none, its updated time and the delivery
// attempts it spent
type asyncOrphan struct {
	asyncPending
	owner    string
	updated  float64
	attempts int
}

// pendingAsync returns the completions of a query that selects the id, the event, the completion time and the dispatch time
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

// orphansAsync returns the orphan candidates of the profile at the time given, by completion time and then id: the finished rows with a
// pending delivery and an event, not updated within authority.DelegationOrphanStale, with no claim or one older than
// authority.DelegationClaimStale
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

// replayAsync returns the completions to offer, in their order, inside the write. Each completion older than
// authority.DelegationReplayMaxAge at the time given is dropped with its claim cleared and left out, and its result stays readable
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
				Msg("A background result is older than the replay limit, so it was dropped and is not offered again. Its result stays readable")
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

// asyncDropSpent drops the pending delivery of the unit inside the write with its claim cleared, because its delivery attempts ran out
func asyncDropSpent(ctx context.Context, tx *sql.Tx, profile, delegation string, at float64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE async_delegations SET delivery_state = 'dropped', delivery_claim = NULL, delivery_claimed_at = NULL,
		`+asyncStamp+` WHERE delegation_id = ? AND profile = ? AND delivery_state = 'pending'`, at, delegation, profile); err != nil {
		return err
	}
	asyncSpent(profile, delegation)
	return nil
}

// asyncSpent logs that the delivery of the unit spent its attempts and was dropped
func asyncSpent(profile, delegation string) {
	log.Warn().Str("delegation", delegation).Str("profile", profile).Int("attempts", authority.DelegationMaxDeliveries).
		Msg("A background result used up its delivery attempts, so it was dropped and is not offered again. Its result stays readable")
}

// asyncIdentity checks the profile and then each pair of field and value with authority.Identity, before a verb opens a transaction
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

// asyncChanged returns whether the statement changed exactly one row
func asyncChanged(result sql.Result) (bool, error) {
	n, err := result.RowsAffected()
	return n == 1, err
}

// DispatchDelegation records the background unit as running, its delivery pending with no attempt spent, owned by dispatch.Owner (no
// owner when empty) and stamped with the updated time now, in place of an earlier row of its id in the profile. An id that another
// profile holds is the admission_conflict refusal for field delegation_id, with nothing written. A task or record with no JSON form is
// an invalid_params refusal for field task or record. Every other refusal comes before the write.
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
			return fault.Refuse(fault.ReasonAdmissionConflict, "delegation_id", "another profile holds this delegation id")
		default:
			// The row it replaces may carry a time the clock has not reached, and a reader of that row must see a new time
			at = max(at, updated+0.000001)
		}
		_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO async_delegations (delegation_id, profile, origin_session, origin_ui_session_id,
			parent_session_id, origin_session_id, state, dispatched_at, updated_at, task_json, record_json, delivery_state, delivery_attempts, owner)
			VALUES (?, ?, ?, ?, NULLIF(?, ''), ?, 'running', ?, ?, ?, ?, 'pending', 0, NULLIF(?, ''))`, dispatch.ID, profile, dispatch.SessionKey,
			dispatch.UISession, dispatch.Parent, dispatch.OriginSession, dispatched, at, task, record, dispatch.Owner)
		return err
	})
}

// CompleteDelegation stores the state, completion time, event, result and delivery of the unit and stamps the updated time. A completion
// recorded as delivered is never offered. A missing row writes nothing. The refusals of completion.Check, and an event or result with no
// JSON form (invalid_params for field event or result), come before the write.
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

// RecordUnitChild merges the entry for one finished child into the stored partial result of a running unit: the entry replaces every
// stored entry whose task_index equals its own, and the row stores {"results": [...], "partial": true} and stamps the updated time. A
// stored result that is not an object, or whose results are not a list, starts an empty partial, and a stored item that is not an object
// stays. A missing row, or a unit that no longer runs, writes nothing. A nil entry, or one with no JSON form, is an invalid_params refusal
// for field entry before the write.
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

// RecoverDelegations is the boot recovery, in one write. First the subagent recoveries run, each written only while its record is still
// running or claimed by its owner that is gone, with the limits applied after each when they are not nil. Then each delegation recovery
// whose row still has its ExpectedState and an updated time equal to ExpectedUpdated becomes unknown with its completion time, event,
// result and delivery, and the updated time now. The stored updated time is read back the way every read of this store reads it, so a
// time the caller read compares equal. It returns how many delegation rows it wrote. The refusals of each recovery's Check, and an event
// or result with no JSON form, come before the write.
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

// PruneDelegations bounds the finished history of the profile in one write. It deletes the delivered rows not updated within
// authority.DelegationRetention, then the finished rows past authority.DelegationMaxTerminal, delivered ones first and then the oldest
// updated, then the finished rows with a pending delivery past authority.DelegationMaxPending, the oldest updated first. A unit that an
// owed resumable or expired subagent record of the profile names as its unit stays out of the retention and out of the count and the
// deletes of the terminal cap, and the pending cap counts and deletes it like any row.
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

// TakeReplayable returns the completions of the profile to offer again after a start, in one write: the finished rows with a pending
// delivery and an event, by completion time and then id. A completion older than authority.DelegationReplayMaxAge, by its completion
// time or else its dispatch time, is dropped with its claim cleared and left out.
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

// SweepOrphans is the orphan sweep of the profile, in one write over the candidates that Orphans reads at sweep.Now. A candidate that
// sweep.Selected leaves out is skipped. A candidate that spent authority.DelegationMaxDeliveries attempts is dropped with its claim
// cleared, because its last claimant stopped while it held the final attempt, and a candidate older than
// authority.DelegationReplayMaxAge is dropped the way TakeReplayable drops it. The drops are stamped with sweep.Now. The rest are
// returned, for the caller to offer after the commit.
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

// ClaimDelivery claims a pending completion that has no claim, or a claim older than authority.DelegationClaimStale, for claim, spends one
// attempt and stamps the updated time, and answers whether it did. A row the profile does not have answers true with no write, so a
// completion whose row is gone is still offered once.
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

// ReleaseDelivery gives back claim on a pending completion. Once authority.DelegationMaxDeliveries attempts are spent the delivery becomes
// dropped, and otherwise the claim is cleared; both answer true. A completion under another claim answers false.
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

// DeferDelivery clears claim on a pending completion and refunds the attempt it spent, never below zero, and answers whether it did.
func (c coordination) DeferDelivery(ctx context.Context, profile, delegation, claim string) (bool, error) {
	return c.settleClaim(ctx, profile, delegation, claim, `delivery_attempts = MAX(0, delivery_attempts - 1)`, false)
}

// DropDelivery marks the delivery of a pending completion under claim dropped and clears the claim, and answers whether it did.
func (c coordination) DropDelivery(ctx context.Context, profile, delegation, claim string) (bool, error) {
	return c.settleClaim(ctx, profile, delegation, claim, `delivery_state = 'dropped'`, false)
}

// CompleteDelivery marks the delivery of a pending completion under claim delivered, stamps its delivery time and clears the claim, and
// answers whether it did.
func (c coordination) CompleteDelivery(ctx context.Context, profile, delegation, claim string) (bool, error) {
	return c.settleClaim(ctx, profile, delegation, claim, `delivery_state = 'delivered', delivered_at = ?`, true)
}

// settleClaim clears claim on the pending completion of the unit with the further sets, stamps the updated time and answers whether the
// row changed. When timed is set, the sets take the time of the write as their one argument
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

// MarkDelivered marks the delivery of the unit delivered, with its delivery and updated times now, unless it is delivered already. It
// checks no claim, so a held claim stays stored. It answers whether the row changed.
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

// ReopenCompletion puts a delivered completion with an event back to pending, in one write, and returns it for the caller to offer after
// the commit. A delivered completion that spent authority.DelegationMaxDeliveries attempts becomes dropped instead, and a completion
// older than authority.DelegationReplayMaxAge is dropped once it is pending again. Both answer nil, and so do a row that is not delivered
// and a row the profile does not have.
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

// DeleteDelegation deletes the row of the unit whatever its state: the cleanup of a dispatch whose unit never started.
func (c coordination) DeleteDelegation(ctx context.Context, profile, delegation string) error {
	if err := asyncIdentity(profile, "delegation_id", delegation); err != nil {
		return err
	}
	return c.s.asyncWrite(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM async_delegations WHERE delegation_id = ? AND profile = ?`, delegation, profile)
		return err
	})
}

// asyncUnchanged reports whether the row of the unit in the profile still has the updated time expected, read inside the write and
// converted the way every read of this store converts it. A missing row has none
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

// ReviseDelegation stores record, the facts icebath keeps about the unit beyond the delivery protocol, while the row still has the updated
// time expected, and stamps the updated time. It answers false with nothing written when the row moved or is gone. A nil record stores an
// empty object, and a record with no JSON form is an invalid_params refusal for field record before the write.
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

// ForgetDelegation deletes the row of the unit while it still has the updated time expected, compared the way ReviseDelegation compares
// it, and answers false with nothing deleted when the row moved or is gone.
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

// MoveDelegations moves every ledger row of the profile from to the profile to, for a renamed profile, in one write that stamps the
// updated time of each, and returns how many rows moved. Both names are checked with authority.Identity for field profile, and a move to
// the same profile moves nothing.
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

// moveDelegations moves every ledger row of the profile old to the profile renamed inside the caller's write, stamping the updated time
// of each, and returns how many rows moved. MoveDelegations runs it, and so does the rename of a profile, which moves its ledger with its
// sessions in one write, the way upstream's ledger moves with the store file in the folder of the profile
func moveDelegations(ctx context.Context, tx *sql.Tx, old, renamed string) (int, error) {
	result, err := tx.ExecContext(ctx, `UPDATE async_delegations SET profile = ?, `+asyncStamp+` WHERE profile = ?`, renamed, now(), old)
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	return int(n), err
}

// clearDelegations deletes every ledger row of the profile inside the write that clears a removed profile with its sessions, the way
// upstream's ledger goes with the store file in the folder of the profile
func clearDelegations(ctx context.Context, tx *sql.Tx, profile string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM async_delegations WHERE profile = ?`, profile)
	return err
}

// Delegation returns the row of the unit, or nil when the profile has none with the id.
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
		return nil, &fault.StoreError{Kind: fault.ErrCorrupt, Text: "The background delegation " + delegation + " is stored damaged, so it " +
			"could not be read. Check the session database with Repair in /storage.", Err: err}
	}
	return &found[0], nil
}

// Delegations returns every row of the profile, by dispatch time and then id.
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

// DelegationProfiles returns the profiles that have ledger rows, sorted.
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

// InflightDelegations returns every running row of the profile, by dispatch time and then id, each with the updated time that the
// compare of RecoverDelegations reads.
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

// FinishedDelegations returns the finished rows of the profile that match either selector of query and completed within
// authority.DelegationFailureWindow before query.Now, the newest completion first and then the greatest id, at most query.Most() of
// them. Task and Result are objects in each row: an empty object when the row stores none, text that is not JSON or a value that is not
// an object. A query with no selector returns no row without a read.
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

// HasReplayable reports whether TakeReplayable has a row of the profile to return or drop.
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

// OrphanOwners returns the distinct owners of the orphan candidates of the profile at the time given, sorted, with an empty string for
// the candidates no process owns. The zero time is the clock of the store.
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

// Orphans returns every orphan candidate of the profile at the time given, by completion time and then id: a finished row with a pending
// delivery and an event, not updated within authority.DelegationOrphanStale before that time, with no claim or a claim older than
// authority.DelegationClaimStale. The zero time is the clock of the store.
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

// OrphanOffers returns what SweepOrphans returns for the same arguments, without its drops: the selected candidates that have attempts
// left and are not older than authority.DelegationReplayMaxAge at sweep.Now.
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

// AdmittedCompletion returns what ReopenCompletion returns, without its write: the delivered completion with an event that has attempts
// left and is not older than authority.DelegationReplayMaxAge, and nil for every other row and for a row the profile does not have.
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
