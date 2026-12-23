package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"math/big"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Ledger operations for the async_delegations receipt stream. Rows belong to the dispatching execution, its session, and its profile, and
// reuse the owner-side storage helpers for consistent serialization and updated_at handling. Post-fence payload validation rejects with a
// bare invalid_params refusal.

// delegationStream stores the active execution context and any exhausted delegation ID to log after the receipt commits.
type delegationStream struct {
	execution string
	process   workers.Process
	// spent and spentProfile record a delegation dropped after exhausting delivery attempts.
	spent, spentProfile string
}

// Ledger executes one workers.DelegationOperations method on the receipt stream for at.Execution.
// Process identity is validated first (before payload, fences, or receipt replay), though it does not affect receipt digests.
// Non-object payloads fail before fences; all other payload checks run inside the fenced receipt transaction.
func (e executions) Ledger(ctx context.Context, at workers.Ident, process workers.Process, operation string,
	payload json.RawMessage) (json.RawMessage, error) {
	if err := process.Check(at.Execution); err != nil {
		return nil, err
	}
	stream := &delegationStream{execution: at.Execution, process: process}
	answer, err := e.s.receipt(ctx, at, operation, payload, stream.operations())
	if err != nil {
		return nil, err
	}
	if stream.spent != "" {
		asyncSpent(stream.spentProfile, stream.spent)
	}
	return answer, nil
}

func (d *delegationStream) operations() map[string]operation {
	return map[string]operation{
		workers.OpDelegationDispatch:    d.dispatch,
		workers.OpDelegationComplete:    d.complete,
		workers.OpDelegationChild:       d.child,
		workers.OpDelegationRead:        d.read,
		workers.OpDelegationClaim:       d.claim,
		workers.OpDelegationAck:         d.verdict(workers.OpDelegationAck),
		workers.OpDelegationDrop:        d.verdict(workers.OpDelegationDrop),
		workers.OpDelegationDefer:       d.verdict(workers.OpDelegationDefer),
		workers.OpDelegationRelease:     d.verdict(workers.OpDelegationRelease),
		workers.OpDelegationUnscheduled: d.withdraw,
	}
}

// dispatch handles delegation.dispatch, validating payload shape, producer surface, route alignment, ID uniqueness, and process checks
// before inserting a running async_delegations row with pending delivery.
func (d *delegationStream) dispatch(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if !delegationShape(payload, "delegation_id", "task", "dispatched_at", "session_key", "parent_session_id", "origin_ui_session_id",
		"origin_session_id") {
		return nil, delegationInvalid()
	}
	id, ok := delegationText(payload.Value("delegation_id"))
	if !ok {
		return nil, delegationInvalid()
	}
	dispatched, ok := delegationNumber(payload.Value("dispatched_at"))
	if !ok {
		return nil, delegationInvalid()
	}
	task, ok := payload.Value("task").(*jsonx.Object)
	if !ok || !delegationKeys(task, authority.DelegationTaskKeys()) {
		return nil, delegationInvalid()
	}
	var surface, key, profile string
	err := tx.QueryRowContext(ctx, `SELECT surface, COALESCE(session_key, ''), profile FROM sessions WHERE id = ?`, session).Scan(&surface, &key,
		&profile)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, fault.Refuse(fault.ReasonUnsupportedProducer, "session_id", "execution session does not exist")
	case err != nil:
		return nil, err
	case !workers.Dispatches(surface):
		return nil, fault.Refuse(fault.ReasonUnsupportedProducer, "surface", "sessions on this surface run background calls inline")
	}
	if !delegationIs(payload.Value("parent_session_id"), session) || !delegationIs(payload.Value("session_key"), key) ||
		!delegationIs(payload.Value("origin_ui_session_id"), "", session) || !delegationIs(payload.Value("origin_session_id"), "", session) {
		return nil, fault.Refuse(fault.ReasonPermissionDenied, "route", "dispatch route does not match session")
	}
	var existingProfile string
	switch err := tx.QueryRowContext(ctx, `SELECT profile FROM async_delegations WHERE delegation_id = ?`, id).Scan(&existingProfile); {
	case err == nil:
		if existingProfile == profile {
			if _, err := delegationOwned(ctx, tx, session, d.execution, id); err != nil {
				return nil, err
			}
		}
		// Exact retries already replayed above via stored receipts, so an existing row here is a conflicting dispatch.
		return nil, fault.Refuse(fault.ReasonAdmissionConflict, "delegation_id", "delegation id already exists")
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	}
	if d.process.Refused != "" {
		return nil, fault.Refuse(d.process.Refused, "process", "dispatching process failed validation")
	}
	stored, err := asyncJSON("task", task)
	if err != nil {
		return nil, delegationInvalid()
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO async_delegations (delegation_id, profile, origin_session, origin_ui_session_id,
		parent_session_id, origin_session_id, state, dispatched_at, updated_at, task_json, delivery_state, delivery_attempts, owner,
		owner_execution_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)`, id, profile, key, payload.Value("origin_ui_session_id"), session,
		payload.Value("origin_session_id"), string(authority.DelegationRunning), dispatched, now(), stored, string(authority.DeliveryPending),
		d.process.Key, d.execution); err != nil {
		return nil, err
	}
	return map[string]any{"value": nil}, nil
}

// complete handles delegation.complete, recording completion state, timestamps, serialized event/result, and optional delivery state.
func (d *delegationStream) complete(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	keys := []string{"event", "result"}
	delivery := authority.DeliveryPending
	if sent, found := payload.Get("delivery"); found {
		keys = append(keys, "delivery")
		text, ok := sent.(string)
		if !ok || !slices.Contains(authority.CompletionDeliveries(), authority.DeliveryState(text)) {
			return nil, delegationInvalid()
		}
		delivery = authority.DeliveryState(text)
	}
	if !delegationShape(payload, keys...) {
		return nil, delegationInvalid()
	}
	event, ok := payload.Value("event").(*jsonx.Object)
	if !ok || !delegationKeys(event, authority.DelegationEventKeys()) || !delegationIs(event.Value("type"), workers.CompletionEventType) {
		return nil, delegationInvalid()
	}
	status, ok := event.Value("status").(string)
	if !ok || !authority.DelegationState(status).Completion() {
		return nil, delegationInvalid()
	}
	result, ok := payload.Value("result").(*jsonx.Object)
	if !ok {
		return nil, delegationInvalid()
	}
	r, err := delegationOwned(ctx, tx, session, d.execution, event.Value("delegation_id"))
	if err != nil {
		return nil, err
	}
	if !delegationRoute(event, r.delegation) {
		return nil, fault.Refuse(fault.ReasonPermissionDenied, "route", "completion route does not match dispatch")
	}
	completed, ok := delegationNumber(event.Value("completed_at"))
	if !ok {
		return nil, delegationInvalid()
	}
	if r.state != string(authority.DelegationRunning) {
		return nil, fault.Refuse(fault.ReasonAdmissionConflict, "state", "delegation already completed")
	}
	storedEvent, err := asyncJSON("event", event)
	if err != nil {
		return nil, delegationInvalid()
	}
	storedResult, err := asyncJSON("result", result)
	if err != nil {
		return nil, delegationInvalid()
	}
	if _, err := tx.ExecContext(ctx, `UPDATE async_delegations SET state = ?, completed_at = ?, event_json = ?, result_json = ?,
		delivery_state = ?, `+asyncStamp+` WHERE delegation_id = ?`, status, completed, storedEvent, storedResult, string(delivery), now(),
		r.delegation.ID); err != nil {
		return nil, err
	}
	return map[string]any{"value": nil}, nil
}

// child handles delegation.child, merging an incremental child entry by task_index into result_json while the delegation is running.
func (d *delegationStream) child(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if !delegationShape(payload, "delegation_id", "entry") {
		return nil, delegationInvalid()
	}
	r, err := delegationOwned(ctx, tx, session, d.execution, payload.Value("delegation_id"))
	if err != nil {
		return nil, err
	}
	entry, ok := payload.Value("entry").(*jsonx.Object)
	if !ok || !delegationIndex(entry.Value("task_index")) {
		return nil, delegationInvalid()
	}
	if r.state != string(authority.DelegationRunning) {
		return map[string]any{"value": nil}, nil
	}
	merged, err := delegationMerge(r.delegation.ID, r.result, entry)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE async_delegations SET result_json = ?, `+asyncStamp+` WHERE delegation_id = ?`, merged, now(),
		r.delegation.ID); err != nil {
		return nil, err
	}
	return map[string]any{"value": nil}, nil
}

// read handles delegation.read, returning the delegation summary and decoded result.
func (d *delegationStream) read(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if !delegationShape(payload, "delegation_id") {
		return nil, delegationInvalid()
	}
	r, err := delegationOwned(ctx, tx, session, d.execution, payload.Value("delegation_id"))
	if err != nil {
		return nil, err
	}
	row, err := r.row()
	if err != nil {
		return nil, err
	}
	var completed any
	if r.completed.Valid {
		completed = r.completed.Float64
	}
	return map[string]any{"value": jsonx.NewObject("delegation_id", row.ID, "origin_session", row.SessionKey, "state", r.state,
		"dispatched_at", r.dispatched, "completed_at", completed, "delivery_state", r.delivery, "delivery_attempts", row.Attempts,
		"origin_session_id", row.OriginSession, "result", row.Result)}, nil
}

// claim handles delegation.claim, acquiring an unclaimed or stale pending delivery claim for a completed delegation.
func (d *delegationStream) claim(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if !delegationShape(payload, "delegation_id", "claim_id") {
		return nil, delegationInvalid()
	}
	r, err := delegationOwned(ctx, tx, session, d.execution, payload.Value("delegation_id"))
	if err != nil {
		return nil, err
	}
	token, ok := delegationText(payload.Value("claim_id"))
	if !ok {
		return nil, delegationInvalid()
	}
	at := now()
	if r.state == string(authority.DelegationRunning) {
		return map[string]any{"value": false}, nil
	}
	result, err := tx.ExecContext(ctx, `UPDATE async_delegations SET delivery_claim = ?, delivery_claimed_at = ?,
		delivery_attempts = delivery_attempts + 1, `+asyncStamp+` WHERE delegation_id = ? AND delivery_state = 'pending'
		AND (delivery_claim IS NULL OR delivery_claimed_at < ?)`, token, at, at, r.delegation.ID, at-authority.DelegationClaimStale.Seconds())
	if err != nil {
		return nil, err
	}
	claimed, err := asyncChanged(result)
	if err != nil {
		return nil, err
	}
	return map[string]any{"value": claimed}, nil
}

// verdict returns a handler for delegation.ack, delegation.drop, delegation.defer, or delegation.release.
// Release drops the delivery once delivery_attempts reaches authority.DelegationMaxDeliveries.
func (d *delegationStream) verdict(name string) operation {
	return func(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
		d.spent, d.spentProfile = "", ""
		if !delegationShape(payload, "delegation_id", "claim_id") {
			return nil, delegationInvalid()
		}
		r, err := delegationOwned(ctx, tx, session, d.execution, payload.Value("delegation_id"))
		if err != nil {
			return nil, err
		}
		token, ok := delegationText(payload.Value("claim_id"))
		if !ok {
			return nil, delegationInvalid()
		}
		at, id := now(), r.delegation.ID
		// updateClaim clears the delivery claim and applies constant SQL fragments when token owns the pending delivery.
		updateClaim := func(sets, also string, args ...any) (bool, error) {
			result, err := tx.ExecContext(ctx, `UPDATE async_delegations SET `+sets+`delivery_claim = NULL, delivery_claimed_at = NULL, `+
				asyncStamp+` WHERE delegation_id = ? AND delivery_state = 'pending' AND delivery_claim = ?`+also, args...)
			if err != nil {
				return false, err
			}
			return asyncChanged(result)
		}
		var done bool
		switch name {
		case workers.OpDelegationAck:
			done, err = updateClaim(`delivery_state = 'delivered', delivered_at = ?, `, "", at, at, id, token)
		case workers.OpDelegationDrop:
			done, err = updateClaim(`delivery_state = 'dropped', `, "", at, id, token)
		case workers.OpDelegationDefer:
			done, err = updateClaim(`delivery_attempts = MAX(0, delivery_attempts - 1), `, "", at, id, token)
		default:
			done, err = updateClaim(`delivery_state = 'dropped', `, ` AND delivery_attempts >= ?`, at, id, token, authority.DelegationMaxDeliveries)
			if err == nil && done {
				d.spent, d.spentProfile = id, r.delegation.Profile
			} else if err == nil {
				done, err = updateClaim("", "", at, id, token)
			}
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"value": done}, nil
	}
}

// withdraw handles delegation.unscheduled, removing a running delegation that has not recorded any result.
func (d *delegationStream) withdraw(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if !delegationShape(payload, "delegation_id") {
		return nil, delegationInvalid()
	}
	r, err := delegationOwned(ctx, tx, session, d.execution, payload.Value("delegation_id"))
	if err != nil {
		return nil, err
	}
	if r.state != string(authority.DelegationRunning) || r.result.Valid {
		return nil, fault.Refuse(fault.ReasonAdmissionConflict, "state", "delegation is no longer running or already has a result")
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM async_delegations WHERE delegation_id = ?`, r.delegation.ID); err != nil {
		return nil, err
	}
	return map[string]any{"value": nil}, nil
}

// PendingEvent returns the pending completion event JSON for delegation without creating a receipt, or null if not pending.
func (e executions) PendingEvent(ctx context.Context, execution, session, delegation string) (json.RawMessage, error) {
	var event json.RawMessage
	err := e.s.asyncRead(ctx, func(ctx context.Context, q querier) error {
		event = nil
		r, err := delegationOwned(ctx, q, session, execution, delegation)
		if err != nil {
			return err
		}
		event = json.RawMessage("null")
		if r.delivery != string(authority.DeliveryPending) || !r.event.Valid {
			return nil
		}
		if _, err := asyncValue(r.delegation.ID, "event", r.event); err != nil {
			return err
		}
		event = json.RawMessage(r.event.String)
		return nil
	})
	if err != nil {
		return nil, typed(err, session)
	}
	return event, nil
}

// delegationOwned fetches the async_delegations row and verifies profile visibility and parent-session/execution ownership.
func delegationOwned(ctx context.Context, q querier, session, execution string, delegation any) (asyncRow, error) {
	id, ok := delegationText(delegation)
	if !ok {
		return asyncRow{}, delegationInvalid()
	}
	var profile sql.NullString
	r, err := scanAsync(func(dest ...any) error {
		return q.QueryRowContext(ctx, `SELECT `+asyncColumns+`, (SELECT profile FROM sessions WHERE id = ?) FROM async_delegations
			WHERE delegation_id = ?`, session, id).Scan(append(dest, &profile)...)
	})
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return asyncRow{}, fault.Refuse(fault.ReasonNotFound, "delegation_id", "delegation not found")
	case err != nil:
		return asyncRow{}, err
	case profile.Valid && r.delegation.Profile != profile.String:
		return asyncRow{}, fault.Refuse(fault.ReasonNotFound, "delegation_id", "delegation not found in profile")
	case r.delegation.Parent != session || r.delegation.Execution != execution:
		return asyncRow{}, fault.Refuse(fault.ReasonPermissionDenied, "delegation_id", "delegation belongs to another session or execution")
	}
	return r, nil
}

func delegationInvalid() error {
	return fault.Refuse(fault.ReasonInvalidParams, "", "")
}

// delegationShape reports whether payload contains exactly the listed keys.
func delegationShape(payload *jsonx.Object, keys ...string) bool {
	if payload.Len() != len(keys) {
		return false
	}
	for _, key := range keys {
		if _, found := payload.Get(key); !found {
			return false
		}
	}
	return true
}

// delegationKeys reports whether every key in object is present in allowed.
func delegationKeys(object *jsonx.Object, allowed []string) bool {
	for _, key := range object.Keys() {
		if !slices.Contains(allowed, key) {
			return false
		}
	}
	return true
}

// delegationText validates and extracts a string accepted by workers.LedgerText.
func delegationText(value any) (string, bool) {
	text, ok := value.(string)
	return text, ok && workers.LedgerText(text)
}

// delegationIs reports whether value is a string matching any target in texts.
func delegationIs(value any, texts ...string) bool {
	text, ok := value.(string)
	return ok && slices.Contains(texts, text)
}

// delegationNumber extracts a non-negative finite number (used for epoch-second timestamps), rejecting booleans.
func delegationNumber(value any) (float64, bool) {
	switch x := value.(type) {
	case int64:
		return float64(x), x >= 0
	case *big.Int:
		f, _ := new(big.Float).SetInt(x).Float64()
		return f, x.Sign() >= 0 && !math.IsInf(f, 0)
	case float64:
		return x, x >= 0 && !math.IsInf(x, 0)
	}
	return 0, false
}

// delegationIndex reports whether value is a non-negative JSON integer (for child task_index), rejecting floats and booleans.
func delegationIndex(value any) bool {
	switch x := value.(type) {
	case int64:
		return x >= 0
	case *big.Int:
		return x.Sign() >= 0
	}
	return false
}

// delegationRoute reports whether every route key in event matches the corresponding column on row (missing keys match empty strings).
func delegationRoute(event *jsonx.Object, row authority.Delegation) bool {
	stored := map[string]string{"origin_session": row.SessionKey, "parent_session_id": row.Parent, "origin_ui_session_id": row.UISession,
		"origin_session_id": row.OriginSession}
	routes := authority.DelegationRouteKeys()
	for _, key := range slices.Sorted(maps.Keys(routes)) {
		value, found := event.Get(key)
		if !found {
			value = ""
		}
		if !delegationIs(value, stored[routes[key]]) {
			return false
		}
	}
	return true
}

// delegationMerge replaces any existing entry sharing entry's task_index in result_json and marks the result as partial.
func delegationMerge(id string, stored sql.NullString, entry *jsonx.Object) (sql.NullString, error) {
	partial, err := asyncValue(id, "result", stored)
	if err != nil {
		return sql.NullString{}, err
	}
	var results []any
	if object, ok := partial.(*jsonx.Object); ok {
		results, _ = object.Value("results").([]any)
	}
	index := entry.Value("task_index")
	remaining := slices.DeleteFunc(slices.Clone(results), func(item any) bool {
		prior, ok := item.(*jsonx.Object)
		return ok && jsonx.Equal(prior.Value("task_index"), index)
	})
	return asyncJSON("result", jsonx.NewObject("results", append(remaining, entry), "partial", true))
}
