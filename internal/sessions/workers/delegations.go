package workers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// The delegation ledger operations of the receipt stream. An execution that dispatches background delegations keeps their rows through
// them while it lives, in the same table the owner side of the coordination contract serves, and once it ended the owner side takes
// over the rows. A row belongs to the execution that dispatched it and to the session of that execution: every operation but the
// dispatch first checks that the delegation id is ledger text (invalid_params), that the row exists (not_found), and that it belongs to
// this session and this execution (permission_denied). Each operation goes to the store with the verified Process of the stream, apart
// from its payload, and the store checks that identity first, before the payload, the fences and the replay of a stored receipt. A
// payload that is not a JSON object is invalid_params before the fences, and every other payload check refuses with a bare
// invalid_params after them. The vocabulary of the rows is the coordination contract's: authority.DelegationTaskKeys,
// authority.DelegationRouteKeys, authority.DelegationEventKeys, authority.CompletionStates, authority.CompletionDeliveries,
// authority.DelegationMaxDeliveries and authority.DelegationClaimStale.
const (
	// OpDelegationDispatch records a running delegation of this execution
	OpDelegationDispatch = "delegation.dispatch"
	// OpDelegationComplete records the outcome of a running delegation
	OpDelegationComplete = "delegation.complete"
	// OpDelegationChild merges the partial result of one child into a running delegation
	OpDelegationChild = "delegation.child"
	// OpDelegationRead reads a delegation
	OpDelegationRead = "delegation.read"
	// OpDelegationClaim claims the pending delivery of a finished delegation for a claim token
	OpDelegationClaim = "delegation.claim"
	// OpDelegationAck marks the delivery a claim holds as delivered
	OpDelegationAck = "delegation.ack"
	// OpDelegationDrop drops the delivery a claim holds
	OpDelegationDrop = "delegation.drop"
	// OpDelegationDefer gives back the attempt a claim spent
	OpDelegationDefer = "delegation.defer"
	// OpDelegationRelease releases a claim and drops the delivery once its attempts reached the cap
	OpDelegationRelease = "delegation.release"
	// OpDelegationUnscheduled withdraws a delegation whose work was never scheduled
	OpDelegationUnscheduled = "delegation.unscheduled"
)

// DelegationOperations returns every ledger operation of the receipt stream, the closed family the ledger entry point of a store runs
// for the typed verbs in this file. A stream sends an operation of this family to that entry point with its Process, and every other
// operation without one.
func DelegationOperations() []string {
	return []string{OpDelegationDispatch, OpDelegationComplete, OpDelegationChild, OpDelegationRead, OpDelegationClaim, OpDelegationAck,
		OpDelegationDrop, OpDelegationDefer, OpDelegationRelease, OpDelegationUnscheduled}
}

// CompletionEventType is the type every completion event carries. The store refuses an event of any other type as invalid_params.
const CompletionEventType = "async_delegation"

// UndeliveredSurfaces returns the surfaces whose sessions can't receive a background result after their turn ends: a one-shot run
// prints one answer and exits, and nobody reads a scheduled job after its turn. The agent runs a background call of such a session
// inside its turn, and the ledger refuses a dispatch from one as unsupported_producer.
func UndeliveredSurfaces() []string {
	return []string{"oneshot", "cron"}
}

// Dispatches reports whether a session on the surface may dispatch a background delegation through the ledger: every surface but those
// UndeliveredSurfaces lists, so a terminal, the desktop, an editor, the API and every chat app may.
func Dispatches(surface string) bool {
	return !slices.Contains(UndeliveredSurfaces(), surface)
}

// LedgerTextMax caps the characters of a delegation id, a claim token, and the execution id and process key of a ledger write.
const LedgerTextMax = 512

// LedgerText reports whether value is text the ledger takes: UTF-8 text with 1 to LedgerTextMax characters.
func LedgerText(value string) bool {
	return value != "" && utf8.ValidString(value) && utf8.RuneCountInString(value) <= LedgerTextMax
}

// Process is the verified identity of the icebath process a ledger write comes from. It travels apart from the payload, so it is not
// part of the receipt digest, and a replay answers under any well formed process.
type Process struct {
	// Key is the running key of the process, which a dispatch stores as the owner of the delegation. The key folds the process id and
	// its start time, so a key found dead never names a live process
	Key string
	// Refused is the verdict of the probe the caller ran on the process before the call: empty when the process runs and belongs to
	// this settings folder, fault.ReasonWorkerNotLive when it ended, and fault.ReasonPermissionDenied when it belongs to another user or
	// folder. A dispatch raises it after its duplicate check and before its insert, and an exact replay ignores it
	Refused string
}

// Check returns nil when execution and p form an identity the ledger takes: the execution id and the process key are ledger text, and
// Refused is empty or one of the two probe verdicts. Otherwise it returns an invalid_params refusal. The ledger runs it before it reads
// the payload, the fences or a stored receipt, so a malformed identity is refused even where a well formed one would replay.
func (p Process) Check(execution string) error {
	switch {
	case !LedgerText(execution):
		return fault.Refuse(fault.ReasonInvalidParams, "execution_id", "the execution id is not text of 1 to 512 characters")
	case !LedgerText(p.Key):
		return fault.Refuse(fault.ReasonInvalidParams, "process", "the process key is not text of 1 to 512 characters")
	case p.Refused != "" && p.Refused != fault.ReasonWorkerNotLive && p.Refused != fault.ReasonPermissionDenied:
		return fault.Refuse(fault.ReasonInvalidParams, "probe_refused", "the probe verdict is neither worker_not_live nor permission_denied")
	}
	return nil
}

// Dispatch is the payload of a dispatch: the delegation id, its task, the time of the dispatch and the four route keys a completion
// repeats. Its payload always has all seven keys.
type Dispatch struct {
	// ID is the delegation id
	ID string
	// Task is the task the delegation runs, with keys from authority.DelegationTaskKeys. A nil task sends null
	Task map[string]any
	// Dispatched is when the delegation was dispatched, in seconds since the Unix epoch, stored as sent
	Dispatched float64
	// Key is the session key of the dispatching session, empty when it has none, stored as the origin session of the row
	Key string
	// Parent is the dispatching session, which must be the worker session
	Parent string
	// OriginUI and Origin are the window session and the origin session of the dispatch, each empty or the worker session
	OriginUI, Origin string
}

// Payload returns the seven keys of the dispatch.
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

// Completion is the payload of a completion: the notification event, whose delegation id, status, completion time and route keys the
// store checks, the result document, and the delivery the row takes. An empty Delivery is authority.DeliveryPending, and the payload
// of a pending completion has only the event and result keys, as the producer sends it.
type Completion struct {
	// Event is the completion notification, with keys from authority.DelegationEventKeys, the type CompletionEventType and a status from
	// authority.CompletionStates. A nil event sends null
	Event map[string]any
	// Result is the result document of the delegation. A nil result sends null
	Result map[string]any
	// Delivery is the delivery the row takes, one of authority.CompletionDeliveries: delivered for a delegation whose every child waits
	// on a promised automatic resume, which reports on its own, so nothing is offered
	Delivery authority.DeliveryState
}

// Payload returns the event and the result, and the delivery when it is not authority.DeliveryPending.
func (c Completion) Payload() map[string]any {
	payload := map[string]any{"event": opObject(c.Event), "result": opObject(c.Result)}
	if c.Delivery != "" && c.Delivery != authority.DeliveryPending {
		payload["delivery"] = string(c.Delivery)
	}
	return payload
}

// ChildEntry is the payload of a child merge: the delegation id and the partial result of one child, keyed by its task_index, a whole
// number from 0.
type ChildEntry struct {
	ID    string
	Entry map[string]any
}

// Payload returns the two keys of the merge.
func (e ChildEntry) Payload() map[string]any {
	return map[string]any{"delegation_id": e.ID, "entry": opObject(e.Entry)}
}

// Claim is the payload of a claim and of the four verdicts on a claimed delivery: the delegation id and the claim token, which must be
// ledger text.
type Claim struct {
	ID, Token string
}

// Payload returns the two keys of the claim.
func (c Claim) Payload() map[string]any {
	return map[string]any{"delegation_id": c.ID, "claim_id": c.Token}
}

// IDPayload returns the payload of a read and of a withdrawal: the one key delegation_id.
func IDPayload(id string) map[string]any {
	return map[string]any{"delegation_id": id}
}

// Raw is a ledger payload exactly as the producer sent it, well formed or not, in place of the record of its operation. A payload that
// no record can hold, with a key missing or added, still meets the fences first.
type Raw struct {
	Value any
}

// DelegationPayload returns the operation payload a ledger argument stands for: the value of a Raw as sent, the payload of a Dispatch,
// a Completion, a ChildEntry or a Claim, and for anything else, such as a bare delegation id, the one key delegation_id holding it.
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

// SendDelegation sends the ledger operation on p with the payload v stands for, as DelegationPayload maps it, and answers the stored
// result. A payload that is not a JSON object, or that has no JSON form, is the invalid_params refusal of the encoding, and nothing is
// sent, so the stream keeps its next sequence free.
func SendDelegation(ctx context.Context, p Producer, operation string, v any) (json.RawMessage, error) {
	payload, err := authority.CanonicalObject(DelegationPayload(v))
	if err != nil {
		return nil, err
	}
	return p.Persist(ctx, operation, json.RawMessage(payload))
}

// DelegationView is the answer of a read: the state of the delegation, its delivery bookkeeping and its result document.
type DelegationView struct {
	ID string `json:"delegation_id"`
	// Key is the session key the dispatch carried, stored as the origin session of the row
	Key        string                    `json:"origin_session"`
	State      authority.DelegationState `json:"state"`
	Dispatched float64                   `json:"dispatched_at"`
	// Completed is when the delegation finished, nil while it runs
	Completed *float64                `json:"completed_at"`
	Delivery  authority.DeliveryState `json:"delivery_state"`
	Attempts  int                     `json:"delivery_attempts"`
	// Origin is the origin session the dispatch carried
	Origin string `json:"origin_session_id"`
	// Result is the result document, nil before one is stored. Its numbers come back as json.Number, so an integer keeps every digit
	Result map[string]any `json:"result"`
}

// DecodeDelegation reads the stored result of a read: the view under the value key. A result without a view is a permanent store
// failure.
func DecodeDelegation(raw json.RawMessage) (DelegationView, error) {
	var answer struct {
		Value *DelegationView `json:"value"`
	}
	if err := opDecodeNumbers(raw, &answer); err != nil {
		return DelegationView{}, opUnreadable(OpDelegationRead, err)
	}
	if answer.Value == nil {
		return DelegationView{}, opUnreadable(OpDelegationRead, errors.New("the value key holds no view"))
	}
	return *answer.Value, nil
}

// DecodeEvent reads the event of a pending delivery, which the owner reads once a completion committed: the event object, or nil for
// null when no delivery is pending. Its numbers come back as json.Number.
func DecodeEvent(raw json.RawMessage) (map[string]any, error) {
	var event map[string]any
	if err := opDecodeNumbers(raw, &event); err != nil {
		return nil, opUnreadable(OpDelegationComplete, err)
	}
	return event, nil
}

// DispatchDelegation runs delegation.dispatch with the seven keys of dispatch. A session that does not exist, or whose surface Dispatches
// refuses, is unsupported_producer; a parent other than the worker session, a session key other than its own, or a window or origin
// session other than empty or the worker session is permission_denied; an id that exists is checked for ownership, then refused as
// admission_conflict. Only then the probe verdict of the Process is raised, and the row is inserted as running, owned by the process
// key and by this execution. An exact replay answers the stored receipt and ignores the process.
func DispatchDelegation(ctx context.Context, p Producer, dispatch Dispatch) error {
	return opVoid(ctx, p, OpDelegationDispatch, dispatch.Payload())
}

// CompleteDelegation runs delegation.complete with the event and the result of completion, and its delivery when that is not pending.
// A delivery outside authority.CompletionDeliveries, an event with a key outside authority.DelegationEventKeys, a type other than
// CompletionEventType or a status outside authority.CompletionStates, and a result that is not an object are invalid_params. Then the
// ownership by the delegation id of the event, then route keys that differ from the dispatch (permission_denied), then a completion
// time that is not a finite number from 0. A delegation that is no longer running is admission_conflict, so the first completion
// wins. The row takes the status as its state, the completion time, the event, the result and the delivery.
func CompleteDelegation(ctx context.Context, p Producer, completion Completion) error {
	return opVoid(ctx, p, OpDelegationComplete, completion.Payload())
}

// RecordDelegationChild runs delegation.child with the two keys of entry: after the ownership check, an entry whose task_index is not a
// whole number from 0 is invalid_params, and a running delegation keeps one entry for each index in its partial result, which the store
// marks partial. A delegation that is no longer running is left as it is.
func RecordDelegationChild(ctx context.Context, p Producer, entry ChildEntry) error {
	return opVoid(ctx, p, OpDelegationChild, entry.Payload())
}

// ReadDelegation runs delegation.read with {"delegation_id"} and answers the view of the delegation after the ownership check.
func ReadDelegation(ctx context.Context, p Producer, id string) (DelegationView, error) {
	raw, err := Send(ctx, p, OpDelegationRead, IDPayload(id))
	if err != nil {
		return DelegationView{}, err
	}
	return DecodeDelegation(raw)
}

// ClaimDelegationDelivery runs delegation.claim with the two keys of claim. After the ownership check and a token that is ledger text,
// a running delegation answers false; a pending delivery with no claim, or with a claim older than authority.DelegationClaimStale,
// takes the token and spends one attempt, and answers true; anything else answers false.
func ClaimDelegationDelivery(ctx context.Context, p Producer, claim Claim) (bool, error) {
	return opValue[bool](ctx, p, OpDelegationClaim, claim.Payload())
}

// AckDelegationDelivery runs delegation.ack with the two keys of claim: the pending delivery the token holds becomes delivered now and
// its claim is released. It answers false when the token holds no pending delivery.
func AckDelegationDelivery(ctx context.Context, p Producer, claim Claim) (bool, error) {
	return opValue[bool](ctx, p, OpDelegationAck, claim.Payload())
}

// DropDelegationDelivery runs delegation.drop with the two keys of claim: the pending delivery the token holds is dropped and its claim
// is released. It answers false when the token holds no pending delivery.
func DropDelegationDelivery(ctx context.Context, p Producer, claim Claim) (bool, error) {
	return opValue[bool](ctx, p, OpDelegationDrop, claim.Payload())
}

// DeferDelegationDelivery runs delegation.defer with the two keys of claim: the pending delivery the token holds gets back the attempt
// its claim spent, never going below 0, and its claim is released. It answers false when the token holds no pending delivery.
func DeferDelegationDelivery(ctx context.Context, p Producer, claim Claim) (bool, error) {
	return opValue[bool](ctx, p, OpDelegationDefer, claim.Payload())
}

// ReleaseDelegationDelivery runs delegation.release with the two keys of claim: the claim of the token is released, and the delivery
// is dropped once its attempts reached authority.DelegationMaxDeliveries. It answers false when the token holds no pending delivery.
func ReleaseDelegationDelivery(ctx context.Context, p Producer, claim Claim) (bool, error) {
	return opValue[bool](ctx, p, OpDelegationRelease, claim.Payload())
}

// WithdrawDelegation runs delegation.unscheduled with {"delegation_id"}: after the ownership check, a running delegation with no result
// is deleted, and any other is admission_conflict.
func WithdrawDelegation(ctx context.Context, p Producer, id string) error {
	return opVoid(ctx, p, OpDelegationUnscheduled, IDPayload(id))
}

// opDecodeNumbers decodes raw into v, keeping each number of an open document as a json.Number
func opDecodeNumbers(raw json.RawMessage, v any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return decoder.Decode(v)
}
