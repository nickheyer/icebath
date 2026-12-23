package workers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	surfaces "github.com/lotekrelay/icebath/v2/internal/surface"
)

// Delegation ledger operations on the receipt stream. Each operation runs with
// the verified Process identity (checked before payload, fences, and replay).
// Row vocabulary comes from authority.Delegation* and authority.Completion*.
const (
	// OpDelegationDispatch records a running delegation for this execution.
	OpDelegationDispatch = "delegation.dispatch"
	// OpDelegationComplete records a running delegation's outcome.
	OpDelegationComplete = "delegation.complete"
	// OpDelegationChild merges one child's partial result into a running delegation.
	OpDelegationChild = "delegation.child"
	// OpDelegationRead reads a delegation record.
	OpDelegationRead = "delegation.read"
	// OpDelegationClaim claims a finished delegation's pending delivery for a claim token.
	OpDelegationClaim = "delegation.claim"
	// OpDelegationAck marks a claimed delivery as delivered.
	OpDelegationAck = "delegation.ack"
	// OpDelegationDrop drops a claimed delivery.
	OpDelegationDrop = "delegation.drop"
	// OpDelegationDefer releases a claim and refunds its spent delivery attempt.
	OpDelegationDefer = "delegation.defer"
	// OpDelegationRelease releases a claim and drops the delivery once max attempts are reached.
	OpDelegationRelease = "delegation.release"
	// OpDelegationUnscheduled withdraws a delegation with work that was never scheduled.
	OpDelegationUnscheduled = "delegation.unscheduled"
)

// DelegationOperations returns all delegation ledger operations in the receipt stream.
func DelegationOperations() []string {
	return []string{OpDelegationDispatch, OpDelegationComplete, OpDelegationChild, OpDelegationRead, OpDelegationClaim, OpDelegationAck,
		OpDelegationDrop, OpDelegationDefer, OpDelegationRelease, OpDelegationUnscheduled}
}

// CompletionEventType is the required event type for completion notifications.
const CompletionEventType = "async_delegation"

// UndeliveredSurfaces returns surfaces with sessions that cannot receive background results after a turn ends.
func UndeliveredSurfaces() []string {
	return surfaces.Undelivered()
}

// Dispatches reports whether a session on surface may dispatch a background delegation through the ledger.
func Dispatches(surface string) bool {
	return !slices.Contains(UndeliveredSurfaces(), surface)
}

// LedgerTextMax caps the rune length of delegation IDs, claim tokens, execution IDs, and process keys.
const LedgerTextMax = 512

// LedgerText reports whether value is valid non-empty UTF-8 within LedgerTextMax runes.
func LedgerText(value string) bool {
	return value != "" && utf8.ValidString(value) && utf8.RuneCountInString(value) <= LedgerTextMax
}

// Process is the verified identity for the icebath process sending a ledger write.
// It is excluded from the receipt digest so replays succeed under any valid process.
type Process struct {
	// Key is the running process key stored as the delegation owner.
	Key string
	// Refused contains the caller's process probe verdict: empty if live and owned,
	// fault.ReasonWorkerNotLive if exited, or fault.ReasonPermissionDenied if foreign.
	Refused string
}

// Check validates execution and p as a ledger identity, returning invalid_params on failure.
func (p Process) Check(execution string) error {
	switch {
	case !LedgerText(execution):
		return fault.Refuse(fault.ReasonInvalidParams, "execution_id", "execution_id must be 1 to 512 UTF-8 characters")
	case !LedgerText(p.Key):
		return fault.Refuse(fault.ReasonInvalidParams, "process", "process key must be 1 to 512 UTF-8 characters")
	case p.Refused != "" && p.Refused != fault.ReasonWorkerNotLive && p.Refused != fault.ReasonPermissionDenied:
		return fault.Refuse(fault.ReasonInvalidParams, "probe_refused", "probe_refused must be worker_not_live or permission_denied")
	}
	return nil
}

// Dispatch is the payload for delegation.dispatch, always including all seven keys.
type Dispatch struct {
	// ID is the delegation ID.
	ID string
	// Task describes the delegation task using authority.DelegationTaskKeys. Nil sends null.
	Task map[string]any
	// Dispatched is the Unix epoch dispatch timestamp in seconds.
	Dispatched float64
	// Key is the dispatching session routing key, or empty if unset.
	Key string
	// Parent is the dispatching session ID (must match the worker session).
	Parent string
	// OriginUI and Origin identify the UI and origin sessions (empty or the worker session).
	OriginUI, Origin string
}

// Payload returns the seven dispatch keys.
func (d Dispatch) Payload() map[string]any {
	return map[string]any{
		"delegation_id":        d.ID,
		"task":                 opObject(d.Task),
		"dispatched_at":        d.Dispatched,
		"session_key":          d.Key,
		"parent_session_id":    d.Parent,
		"origin_ui_session_id": d.OriginUI,
		"origin_session_id":    d.Origin,
	}
}

// Completion is the payload for delegation.complete. Empty Delivery defaults to
// authority.DeliveryPending and omits the delivery key from Payload.
type Completion struct {
	// Event is the completion notification using authority.DelegationEventKeys. Nil sends null.
	Event map[string]any
	// Result is the delegation result document. Nil sends null.
	Result map[string]any
	// Delivery is one of authority.CompletionDeliveries.
	Delivery authority.DeliveryState
}

// Payload returns event and result, plus delivery when non-empty and not authority.DeliveryPending.
func (c Completion) Payload() map[string]any {
	payload := map[string]any{"event": opObject(c.Event), "result": opObject(c.Result)}
	if c.Delivery != "" && c.Delivery != authority.DeliveryPending {
		payload["delivery"] = string(c.Delivery)
	}
	return payload
}

// ChildEntry is the payload for delegation.child, keyed by task_index.
type ChildEntry struct {
	ID    string
	Entry map[string]any
}

// Payload returns the two child merge keys.
func (e ChildEntry) Payload() map[string]any {
	return map[string]any{"delegation_id": e.ID, "entry": opObject(e.Entry)}
}

// Claim is the payload for delegation.claim and delivery verdict operations.
type Claim struct {
	ID, Token string
}

// Payload returns the two claim keys.
func (c Claim) Payload() map[string]any {
	return map[string]any{"delegation_id": c.ID, "claim_id": c.Token}
}

// IDPayload returns a single-key {"delegation_id": id} payload.
func IDPayload(id string) map[string]any {
	return map[string]any{"delegation_id": id}
}

// Raw wraps an arbitrary ledger payload value for testing or raw forwarding.
type Raw struct {
	Value any
}

// DelegationPayload extracts the operation payload map or raw value from v.
func DelegationPayload(v any) any {
	switch x := v.(type) {
	case Raw:
		return x.Value
	case Dispatch:
		return x.Payload()
	case Completion:
		return x.Payload()
	case ChildEntry:
		return x.Payload()
	case Claim:
		return x.Payload()
	}
	return map[string]any{"delegation_id": v}
}

// SendDelegation encodes v with DelegationPayload and sends operation on p.
// Non-object or unencodable payloads return invalid_params without sending.
func SendDelegation(ctx context.Context, p Producer, operation string, v any) (json.RawMessage, error) {
	payload, err := authority.CanonicalObject(DelegationPayload(v))
	if err != nil {
		return nil, err
	}
	return p.Persist(ctx, operation, json.RawMessage(payload))
}

// DelegationView is the decoded response of delegation.read.
type DelegationView struct {
	ID string `json:"delegation_id"`
	// Key is the origin session key from dispatch.
	Key        string                    `json:"origin_session"`
	State      authority.DelegationState `json:"state"`
	Dispatched float64                   `json:"dispatched_at"`
	// Completed is the completion timestamp, or nil while running.
	Completed *float64                `json:"completed_at"`
	Delivery  authority.DeliveryState `json:"delivery_state"`
	Attempts  int                     `json:"delivery_attempts"`
	// Origin is the origin session ID from dispatch.
	Origin string `json:"origin_session_id"`
	// Result is the result document (numbers decoded as json.Number), or nil before completion.
	Result map[string]any `json:"result"`
}

// DecodeDelegation decodes a stored delegation.read response, failing permanently if value is missing.
func DecodeDelegation(raw json.RawMessage) (DelegationView, error) {
	var answer struct {
		Value *DelegationView `json:"value"`
	}
	if err := opDecodeNumbers(raw, &answer); err != nil {
		return DelegationView{}, opUnreadable(OpDelegationRead, err)
	}
	if answer.Value == nil {
		return DelegationView{}, opUnreadable(OpDelegationRead, errors.New("value key is missing view"))
	}
	return *answer.Value, nil
}

// DecodeEvent decodes a pending delivery event object, or returns nil if no delivery is pending.
func DecodeEvent(raw json.RawMessage) (map[string]any, error) {
	var event map[string]any
	if err := opDecodeNumbers(raw, &event); err != nil {
		return nil, opUnreadable(OpDelegationComplete, err)
	}
	return event, nil
}

// DispatchDelegation runs delegation.dispatch to insert a running delegation owned by the execution and process.
func DispatchDelegation(ctx context.Context, p Producer, dispatch Dispatch) error {
	return opVoid(ctx, p, OpDelegationDispatch, dispatch.Payload())
}

// CompleteDelegation runs delegation.complete to record the completion status, timestamp, event, result, and delivery state.
func CompleteDelegation(ctx context.Context, p Producer, completion Completion) error {
	return opVoid(ctx, p, OpDelegationComplete, completion.Payload())
}

// RecordDelegationChild runs delegation.child to merge one child's partial result by task_index into a running delegation.
func RecordDelegationChild(ctx context.Context, p Producer, entry ChildEntry) error {
	return opVoid(ctx, p, OpDelegationChild, entry.Payload())
}

// ReadDelegation runs delegation.read and returns the DelegationView for id.
func ReadDelegation(ctx context.Context, p Producer, id string) (DelegationView, error) {
	raw, err := Send(ctx, p, OpDelegationRead, IDPayload(id))
	if err != nil {
		return DelegationView{}, err
	}
	return DecodeDelegation(raw)
}

// ClaimDelegationDelivery runs delegation.claim and reports whether the pending delivery was claimed.
func ClaimDelegationDelivery(ctx context.Context, p Producer, claim Claim) (bool, error) {
	return opValue[bool](ctx, p, OpDelegationClaim, claim.Payload())
}

// AckDelegationDelivery runs delegation.ack to mark a claimed delivery as delivered and release its claim.
func AckDelegationDelivery(ctx context.Context, p Producer, claim Claim) (bool, error) {
	return opValue[bool](ctx, p, OpDelegationAck, claim.Payload())
}

// DropDelegationDelivery runs delegation.drop to drop a claimed delivery and release its claim.
func DropDelegationDelivery(ctx context.Context, p Producer, claim Claim) (bool, error) {
	return opValue[bool](ctx, p, OpDelegationDrop, claim.Payload())
}

// DeferDelegationDelivery runs delegation.defer to release a claim and refund its delivery attempt.
func DeferDelegationDelivery(ctx context.Context, p Producer, claim Claim) (bool, error) {
	return opValue[bool](ctx, p, OpDelegationDefer, claim.Payload())
}

// ReleaseDelegationDelivery runs delegation.release to release a claim and drop the delivery if max attempts were reached.
func ReleaseDelegationDelivery(ctx context.Context, p Producer, claim Claim) (bool, error) {
	return opValue[bool](ctx, p, OpDelegationRelease, claim.Payload())
}

// WithdrawDelegation runs delegation.unscheduled to delete an unscheduled running delegation with no result.
func WithdrawDelegation(ctx context.Context, p Producer, id string) error {
	return opVoid(ctx, p, OpDelegationUnscheduled, IDPayload(id))
}

// opDecodeNumbers decodes raw into v while preserving numbers as json.Number.
func opDecodeNumbers(raw json.RawMessage, v any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return decoder.Decode(v)
}
