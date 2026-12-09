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

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The ledger operations of the receipt stream: the rows of async_delegations that a running execution keeps of the background delegations
// it dispatches, in the table the owner side of the coordination contract serves too. A row belongs to the execution that dispatched it,
// to the session of that execution and to the profile of that session. The rows are read and written through the helpers of the owner
// side, so both sides store the same text and move updated_at the same way. Every check of a payload past the fences refuses with a
// bare invalid_params that names no field and no detail

// delegationStream holds the ledger operations of one Ledger call: the execution that writes and the verified process it runs in, and the
// delegation whose delivery a release dropped because its attempts ran out, which Ledger logs once the receipt committed
type delegationStream struct {
	execution string
	process   workers.Process
	// spent and spentProfile name the delegation whose delivery the release dropped and its profile, empty when the release dropped none
	spent, spentProfile string
}

// Ledger runs one operation of workers.DelegationOperations on the receipt stream of at.Execution with the payload as sent, and answers
// the stored result. process.Check refuses a malformed identity of the writing process first, before the payload, the fences and the
// replay of a stored receipt, so it is refused even where a well formed identity would replay; the identity is not part of the payload or
// the digest, so a replay answers under any well formed process. Then the receipt transaction runs, where a payload that is not a JSON
// object is invalid_params before the fences and every other check of the payload comes after them.
//
// Every operation but the dispatch first finds the row of its delegation id: an id that is not ledger text is invalid_params, an id no
// row of the profile of the session holds is not_found, and a row of another session or another execution is permission_denied. A read
// answers {"value": view}, a claim and the four verdicts on a claimed delivery answer {"value": true} when they changed the row and false
// otherwise, and the rest answer {"value": null}.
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

// operations returns the one family of ledger operations the receipt transaction of a Ledger call runs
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

// dispatch is delegation.dispatch: the payload has exactly the seven keys of workers.Dispatch, an id of ledger text, a dispatch time that
// is a finite number from 0 and a task object with keys of authority.DelegationTaskKeys. A session the store does not have, or one whose
// surface workers.Dispatches refuses, is unsupported_producer. The parent must be the session, the session key its own and the window
// and origin sessions empty or the session, else permission_denied. An id a row of the profile holds is checked for ownership and then
// refused as admission_conflict, and so is an id another profile holds. Only then the probe verdict of the process is raised, and the
// row is inserted as running with a pending delivery, owned by the process key and by this execution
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
		return nil, fault.Refuse(fault.ReasonUnsupportedProducer, "session_id", "the session of the execution is gone")
	case err != nil:
		return nil, err
	case !workers.Dispatches(surface):
		return nil, fault.Refuse(fault.ReasonUnsupportedProducer, "surface", "a session on this surface runs its background calls inside its turn")
	}
	if !delegationIs(payload.Value("parent_session_id"), session) || !delegationIs(payload.Value("session_key"), key) ||
		!delegationIs(payload.Value("origin_ui_session_id"), "", session) || !delegationIs(payload.Value("origin_session_id"), "", session) {
		return nil, fault.Refuse(fault.ReasonPermissionDenied, "route", "the route of the dispatch is not the route of the session")
	}
	var held string
	switch err := tx.QueryRowContext(ctx, `SELECT profile FROM async_delegations WHERE delegation_id = ?`, id).Scan(&held); {
	case err == nil:
		if held == profile {
			if _, err := delegationOwned(ctx, tx, session, d.execution, id); err != nil {
				return nil, err
			}
		}
		// An exact resend replayed its receipt before the operation ran, so a row of the id here is another dispatch
		return nil, fault.Refuse(fault.ReasonAdmissionConflict, "delegation_id", "a delegation with this id already exists")
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	}
	if d.process.Refused != "" {
		return nil, fault.Refuse(d.process.Refused, "process", "the process that dispatches the delegation did not pass its check")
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

// complete is delegation.complete: the payload has the event and the result, and the delivery only when it is sent. A delivery outside
// authority.CompletionDeliveries, an event that is not an object with keys of authority.DelegationEventKeys, the type
// workers.CompletionEventType and a status of authority.CompletionStates, and a result that is not an object are invalid_params. Then the
// row of the delegation id of the event, then route keys of the event that differ from the row (permission_denied, an absent key standing
// for empty text), then a completion time that is not a finite number from 0 (invalid_params). A delegation that no longer runs is
// admission_conflict, so the first completion wins. The row takes the status, the completion time, the event, the result and the delivery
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
		return nil, fault.Refuse(fault.ReasonPermissionDenied, "route", "the route of the completion is not the route of the dispatch")
	}
	completed, ok := delegationNumber(event.Value("completed_at"))
	if !ok {
		return nil, delegationInvalid()
	}
	if r.state != string(authority.DelegationRunning) {
		return nil, fault.Refuse(fault.ReasonAdmissionConflict, "state", "the delegation already finished")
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

// child is delegation.child: the payload has exactly the delegation id and the entry, an object whose task_index is a whole number from
// 0, else invalid_params once the row was found. A running delegation keeps the entry in its partial result in place of every stored
// entry of the same task_index, and a delegation that no longer runs is left as it is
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

// read is delegation.read: the payload has exactly the delegation id, and the answer is the view of the row, with its result decoded and
// null before one is stored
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

// claim is delegation.claim: the payload has exactly the delegation id and the claim token, a token of ledger text once the row was
// found. A running delegation answers false. A pending delivery with no claim, or with a claim older than authority.DelegationClaimStale,
// takes the token and spends one attempt, and answers true; anything else answers false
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

// verdict returns the operation of one verdict on a claimed delivery: the payload has exactly the delegation id and the claim token, a
// token of ledger text once the row was found. While the token holds the pending delivery, the claim is released with the verdict: ack
// marks the delivery delivered now, drop drops it, defer gives back the attempt the claim spent, never going below 0, and release drops
// the delivery once its attempts reached authority.DelegationMaxDeliveries. The answer is whether the token held the delivery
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
		// held releases the claim of the token with the sets before it and the condition after it, and reports whether the token held the
		// pending delivery. Only constant fragments enter the statement
		held := func(sets, also string, args ...any) (bool, error) {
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
			done, err = held(`delivery_state = 'delivered', delivered_at = ?, `, "", at, at, id, token)
		case workers.OpDelegationDrop:
			done, err = held(`delivery_state = 'dropped', `, "", at, id, token)
		case workers.OpDelegationDefer:
			done, err = held(`delivery_attempts = MAX(0, delivery_attempts - 1), `, "", at, id, token)
		default:
			done, err = held(`delivery_state = 'dropped', `, ` AND delivery_attempts >= ?`, at, id, token, authority.DelegationMaxDeliveries)
			if err == nil && done {
				d.spent, d.spentProfile = id, r.delegation.Profile
			} else if err == nil {
				done, err = held("", "", at, id, token)
			}
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"value": done}, nil
	}
}

// withdraw is delegation.unscheduled: the payload has exactly the delegation id, and a running delegation with no result stored is
// deleted, because its work was never scheduled. Any other delegation is admission_conflict
func (d *delegationStream) withdraw(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if !delegationShape(payload, "delegation_id") {
		return nil, delegationInvalid()
	}
	r, err := delegationOwned(ctx, tx, session, d.execution, payload.Value("delegation_id"))
	if err != nil {
		return nil, err
	}
	if r.state != string(authority.DelegationRunning) || r.result.Valid {
		return nil, fault.Refuse(fault.ReasonAdmissionConflict, "state", "the delegation finished or holds a result")
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM async_delegations WHERE delegation_id = ?`, r.delegation.ID); err != nil {
		return nil, err
	}
	return map[string]any{"value": nil}, nil
}

// PendingEvent is the one read the owner makes after a completion committed, without a receipt or an epoch. It finds the row the way
// every ledger operation finds it, so a delegation id that is not ledger text is invalid_params, an id no row of the profile of the session
// holds is not_found, and a row of another session or another execution is permission_denied. It answers the stored completion event
// while the delivery is pending, and null otherwise, which workers.DecodeEvent reads.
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

// delegationOwned returns the row of the delegation that the execution on the session owns. An id that is not ledger text is the bare
// invalid_params. A row of another profile than the session's is out of sight, as the ledger of another profile is, so it is not_found
// like an id no row holds. A row whose parent is another session, or that another execution dispatched, is permission_denied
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
		return asyncRow{}, fault.Refuse(fault.ReasonNotFound, "delegation_id", "no delegation has this id")
	case err != nil:
		return asyncRow{}, err
	case profile.Valid && r.delegation.Profile != profile.String:
		return asyncRow{}, fault.Refuse(fault.ReasonNotFound, "delegation_id", "no delegation of the profile has this id")
	case r.delegation.Parent != session || r.delegation.Execution != execution:
		return asyncRow{}, fault.Refuse(fault.ReasonPermissionDenied, "delegation_id", "another execution or session owns the delegation")
	}
	return r, nil
}

// delegationInvalid returns the refusal of a ledger payload that a check past the fences refused: invalid_params with no field and no
// detail
func delegationInvalid() error {
	return fault.Refuse(fault.ReasonInvalidParams, "", "")
}

// delegationShape reports whether the payload has exactly the keys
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

// delegationKeys reports whether every key of the object is one of the allowed keys
func delegationKeys(object *jsonx.Object, allowed []string) bool {
	for _, key := range object.Keys() {
		if !slices.Contains(allowed, key) {
			return false
		}
	}
	return true
}

// delegationText returns the value as ledger text, and false when it is no text or not text workers.LedgerText takes
func delegationText(value any) (string, bool) {
	text, ok := value.(string)
	return text, ok && workers.LedgerText(text)
}

// delegationIs reports whether the value is text equal to one of the texts
func delegationIs(value any, texts ...string) bool {
	text, ok := value.(string)
	return ok && slices.Contains(texts, text)
}

// delegationNumber returns the value as a number of seconds, and false when it is no number, not finite or below 0. A whole number of any
// size counts when it has a finite float form, and a true or false is no number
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

// delegationIndex reports whether the value is a whole number from 0, the task_index of a child entry. A float and a true or false are
// not, however whole
func delegationIndex(value any) bool {
	switch x := value.(type) {
	case int64:
		return x >= 0
	case *big.Int:
		return x.Sign() >= 0
	}
	return false
}

// delegationRoute reports whether every route key of authority.DelegationRouteKeys in the event is text equal to what the row keeps in the
// column of the key, an absent key standing for empty text
func delegationRoute(event *jsonx.Object, row authority.Delegation) bool {
	kept := map[string]string{"origin_session": row.SessionKey, "parent_session_id": row.Parent, "origin_ui_session_id": row.UISession,
		"origin_session_id": row.OriginSession}
	routes := authority.DelegationRouteKeys()
	for _, key := range slices.Sorted(maps.Keys(routes)) {
		value, found := event.Get(key)
		if !found {
			value = ""
		}
		if !delegationIs(value, kept[routes[key]]) {
			return false
		}
	}
	return true
}

// delegationMerge returns the partial result of a running delegation with the entry in place of every stored entry of its task_index:
// {"results": [...], "partial": true}. A stored result that is not an object, or whose results are not a list, starts an empty partial,
// and a stored item that is not an object stays, the way the owner side merges a child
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
	kept := slices.DeleteFunc(slices.Clone(results), func(item any) bool {
		prior, ok := item.(*jsonx.Object)
		return ok && jsonx.Equal(prior.Value("task_index"), index)
	})
	return asyncJSON("result", jsonx.NewObject("results", append(kept, entry), "partial", true))
}
