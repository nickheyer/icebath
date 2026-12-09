package workers

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// Kind is the producer of an execution, stored with it.
type Kind string

// The producer kinds. The store refuses any other kind as invalid_params
const (
	// KindCron is a run the scheduler started
	KindCron Kind = "cron"
	// KindChild is a subagent its parent reserved on its own receipt stream. A child is never adopted: when the process that ran it ends,
	// takeover ends it and its session
	KindChild Kind = "child"
	// KindCompute is a turn of the session, admitted or issued by the process itself, and a run of any source without a kind of its own
	KindCompute Kind = "compute"
	// KindKanban is a run a kanban dispatch started
	KindKanban Kind = "kanban"
)

// Kinds returns every producer kind.
func Kinds() []Kind {
	return []Kind{KindCron, KindChild, KindCompute, KindKanban}
}

// Check returns nil when k is one of Kinds, and an invalid_params refusal for kind otherwise.
func (k Kind) Check() error {
	if slices.Contains(Kinds(), k) {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, "kind", "the kind is not cron, child, compute or kanban")
}

// Status is where an execution stands, stored with it.
type Status string

// The execution statuses. The store keeps no other status
const (
	// StatusRegistered is an execution that has written no receipt and was not adopted yet
	StatusRegistered Status = "registered"
	// StatusRunning is an execution that was adopted or wrote a receipt
	StatusRunning Status = "running"
	// StatusUnknown is an execution whose process ended while it ran, so its outcome is unknown. It blocks the inputs of its session
	// until it is adopted under proof of its secret or resolved
	StatusUnknown Status = "unknown"
	// StatusTerminal is an execution that ended for good
	StatusTerminal Status = "terminal"
)

// Statuses returns every execution status.
func Statuses() []Status {
	return []Status{StatusRegistered, StatusRunning, StatusUnknown, StatusTerminal}
}

// Check returns nil when s is one of Statuses, and an invalid_params refusal for status otherwise.
func (s Status) Check() error {
	if slices.Contains(Statuses(), s) {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, "status", "the status is not registered, running, unknown or terminal")
}

// Live reports whether s is any status but terminal: work that still holds its session, which a delete, a registration, a reservation and
// a settled handoff each refuse to pass.
func (s Status) Live() bool {
	return s != StatusTerminal
}

// Writable reports whether an execution with status s takes a new receipt: registered or running.
func (s Status) Writable() bool {
	return s == StatusRegistered || s == StatusRunning
}

// Record is one execution as the store returns it. The digest of its secret stays in the store, and no verb returns it.
type Record struct {
	Execution string
	// Session is the session the execution is assigned to, which only a compression publication moves
	Session string
	Kind    Kind
	// Epoch is the epoch of the process that owns the execution
	Epoch authority.Epoch
	// Generation is the turn generation of the session the execution is fenced to
	Generation authority.Generation
	Status     Status
	// Sequence is the place the receipts of the execution reached, 0 before the first one
	Sequence int64
}

// Check returns nil when r is a record a store may return: a kind from Kinds, a status from Statuses and a sequence of 0 or above.
// Otherwise it returns an invalid_params refusal for the field that failed.
func (r Record) Check() error {
	if err := r.Kind.Check(); err != nil {
		return err
	}
	if err := r.Status.Check(); err != nil {
		return err
	}
	if r.Sequence < 0 {
		return fault.Refuse(fault.ReasonInvalidParams, "last_sequence", "a receipt sequence is never below 0")
	}
	return nil
}

// Scope is the private bootstrap scope of a reserved execution: the fields its claim covers and the epoch that reserved it. Secret is the
// secret of the execution, so no client event stream ever carries a Scope.
type Scope struct {
	// Profile is the profile the execution runs under
	Profile string
	// Session is the session the execution is assigned to, the physical target of its admission
	Session   string
	Execution string
	// Generation is the turn generation the execution is fenced to, 0 for a child
	Generation authority.Generation
	// PID and Birth identify the process the execution runs in: its process id and its start time in epoch seconds, which the caller
	// verified before the reservation
	PID   int
	Birth float64
	// Secret is the secret the caller minted for the execution
	Secret string
	// Epoch is the epoch that reserved the execution
	Epoch authority.Epoch
}

// Claim returns the claim the execution proves itself with: the fingerprint targeted at its session over its profile_id, session_id,
// execution_id, generation, pid, birth and secret, and the principal it authenticates as. The epoch is not covered. The execution row
// keeps SecretDigest of the claim, so Adopt and VerifyClaim take the claim as the secret of a reserved execution.
func (s Scope) Claim(principal authority.Principal) (string, error) {
	return authority.Fingerprint(s.Session, map[string]any{
		"profile_id":   s.Profile,
		"session_id":   s.Session,
		"execution_id": s.Execution,
		"generation":   int64(s.Generation),
		"pid":          s.PID,
		"birth":        s.Birth,
		"secret":       s.Secret,
		"principal":    string(principal),
	})
}

// Reserve asks for the private compute execution of an admission that Epoch started. The caller verified the process identity, PID and
// Birth, and minted Secret before the call.
type Reserve struct {
	Epoch     authority.Epoch
	Admission string
	// Principal is the principal of the producer, which must own the admission under Owner
	Principal authority.Principal
	Profile   string
	PID       int
	Birth     float64
	Secret    string
	// Owner is the rule that decides whether the stored principal of the admission belongs to Principal. Nil accepts only the same
	// principal
	Owner *authority.OwnerRule
	// Subject is the principal the execution authenticates as, empty when it is Principal
	Subject authority.Principal
}

// Claimant returns the principal the claim of the reserved execution binds: Subject when it is set, and Principal otherwise.
func (r Reserve) Claimant() authority.Principal {
	if r.Subject != "" {
		return r.Subject
	}
	return r.Principal
}

// Child is a reserved subagent execution: its session, its execution id and its generation, which is always 0. On the wire it is the
// child object of a child.reserve result.
type Child struct {
	Session    string               `json:"session_id"`
	Execution  string               `json:"execution_id"`
	Generation authority.Generation `json:"generation"`
}

// ChildReservation is the stored result of child.reserve, a committed receipt either way: Child when the reservation went through, and
// Refused with the code when it did not. On the wire it is {"child": {...}} or {"refused": <code>}.
type ChildReservation struct {
	Refused string `json:"refused,omitempty"`
	Child   *Child `json:"child,omitempty"`
}

// The codes a child.reserve answers when the limits of ChildClaim refuse it
const (
	// RefusedDepth refuses a child that would be deeper than the depth limit
	RefusedDepth = "delegation_depth_exceeded"
	// RefusedCapacity refuses a child while the reserving execution has as many live direct children as the limit allows
	RefusedCapacity = "delegation_capacity"
)

// ChildSecretMin and ChildSecretMax bound the characters of the secret a child.reserve payload carries.
const (
	ChildSecretMin = 16
	ChildSecretMax = 256
)

// ReservePayload returns the payload of child.reserve, {"secret"}, which is all the receipt digest covers.
func ReservePayload(secret string) map[string]any {
	return map[string]any{"secret": secret}
}

// ChildClaim is what the owner reads before a child.reserve, which the store takes as given and the receipt digest does not cover: the
// identity of the process the child runs in, the principal the child authenticates as, the facts of the child session row the owner
// keeps for itself, the two limits, and a refusal the caller already decided.
type ChildClaim struct {
	// Profile is the profile the child runs under: its claim covers it, and its session row takes it, which is another profile than the
	// parent's for a subagent made of a profile
	Profile string
	// PID and Birth identify the process the child runs in, as Scope has them
	PID   int
	Birth float64
	// Principal is the principal the child authenticates as
	Principal authority.Principal
	// Subagent, Transcript, Directory, Provider and Account are the facts of the child session row that only the owner sets, which a
	// later session.create may repeat but never change: the id the subagent run is known by, the path of its transcript file, its
	// working folder, and the provider and account it runs on. Empty leaves a fact unset
	Subagent, Transcript, Directory, Provider, Account string
	// Children caps the live direct children of the reserving execution, and Depth caps the separators in a child execution id
	Children, Depth int
	// Refused is the code the caller refuses with before the limits, such as for a session that is closing, and empty when it refuses
	// nothing
	Refused string
}

// Refuses returns the code a child.reserve answers for the reserving execution with live direct children that are not terminal, and an
// empty string when the reservation goes through. Refused comes first. Then the depth: a child id holds one separator more than the id
// of the execution, and a child deeper than Depth is refused. Then the capacity: live at Children or above is refused.
func (c ChildClaim) Refuses(execution string, live int) string {
	switch {
	case c.Refused != "":
		return c.Refused
	case Depth(execution)+1 > c.Depth:
		return RefusedDepth
	case live >= c.Children:
		return RefusedCapacity
	}
	return ""
}

// Scope returns the scope a child reserved under the claim proves itself with, with secret from the child.reserve payload.
func (c ChildClaim) Scope(child Child, secret string) Scope {
	return Scope{Profile: c.Profile, Session: child.Session, Execution: child.Execution, Generation: child.Generation, PID: c.PID,
		Birth: c.Birth, Secret: secret}
}

// The bounds the usage operations check after the fences: a counter is a whole number from 0 to UsageCountMax, a cost is a number from
// 0 to UsageCostMax, and a text value holds at most UsageTextMax characters.
const (
	UsageCountMax = 1 << 53
	UsageCostMax  = 1e12
	UsageTextMax  = 4096
)

// UsageKeys lists the keys a usage.main payload may carry, and AuxUsageKeys those a usage.auxiliary payload may carry. The store refuses
// a payload with any other key as invalid_params.
var (
	UsageKeys = []string{"input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "reasoning_tokens", "api_call_count",
		"estimated_cost_usd", "actual_cost_usd", "cost_status", "cost_source", "pricing_version", "model", "billing_provider",
		"billing_base_url", "billing_mode", "absolute", "task", "source", "prompt_cache_clock"}
	AuxUsageKeys = []string{"input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "reasoning_tokens",
		"api_call_count", "estimated_cost_usd", "model", "billing_provider", "billing_base_url", "task"}
)

// Usage is the payload of usage.main: any subset of its keys, where a nil field leaves its key out, so an absent key stays out of the
// digest.
type Usage struct {
	// Input, Output, CacheRead, CacheWrite and Reasoning count tokens, and Calls counts model calls
	Input, Output, CacheRead, CacheWrite, Reasoning, Calls *int64
	// Estimated and Actual are costs in US dollars
	Estimated, Actual *float64
	// CostStatus and CostSource say how the cost is known, and Pricing names the price table it came from
	CostStatus, CostSource, Pricing *string
	// Model is the model the calls ran on, and Provider, BaseURL and Mode are the billing route
	Model, Provider, BaseURL, Mode *string
	// Absolute sets the counters to these values in place of adding them, and records no attribution row
	Absolute *bool
	// Task names the part of the work the calls served, for the attribution row
	Task *string
	// Source is the surface of the execution. The store sets it aside before it checks the other keys, and it fills an unset created
	// surface of the session and of the compression ancestors that share it
	Source *string
	// Clock is the prompt cache clock. When it is a JSON object, the store stamps the durable context generation of the session into it
	// before it stores it, and any other text is stored as sent. The digest covers it as sent
	Clock *string
}

// Payload returns the usage as the wire carries it: each key of UsageKeys whose field is set.
func (u Usage) Payload() map[string]any {
	return setFields([]usageField{
		{"input_tokens", opOptional(u.Input)}, {"output_tokens", opOptional(u.Output)},
		{"cache_read_tokens", opOptional(u.CacheRead)}, {"cache_write_tokens", opOptional(u.CacheWrite)},
		{"reasoning_tokens", opOptional(u.Reasoning)}, {"api_call_count", opOptional(u.Calls)},
		{"estimated_cost_usd", opOptional(u.Estimated)}, {"actual_cost_usd", opOptional(u.Actual)},
		{"cost_status", opOptional(u.CostStatus)}, {"cost_source", opOptional(u.CostSource)},
		{"pricing_version", opOptional(u.Pricing)}, {"model", opOptional(u.Model)},
		{"billing_provider", opOptional(u.Provider)}, {"billing_base_url", opOptional(u.BaseURL)},
		{"billing_mode", opOptional(u.Mode)}, {"absolute", opOptional(u.Absolute)}, {"task", opOptional(u.Task)},
		{"source", opOptional(u.Source)}, {"prompt_cache_clock", opOptional(u.Clock)},
	})
}

// AuxUsage is the payload of usage.auxiliary, the usage of an auxiliary model call: Task always, and any subset of the other keys, where
// a nil field leaves its key out.
type AuxUsage struct {
	// Task names the auxiliary work, such as a title or a summary. The store refuses an empty task as invalid_params
	Task string
	// Input, Output, CacheRead, CacheWrite and Reasoning count tokens, and Calls counts model calls, 1 when nil
	Input, Output, CacheRead, CacheWrite, Reasoning, Calls *int64
	// Estimated is the cost in US dollars
	Estimated *float64
	// Model is the model the calls ran on, unknown when nil, and Provider and BaseURL are the billing route, unset when nil
	Model, Provider, BaseURL *string
}

// Payload returns the usage as the wire carries it: task, and each other key of AuxUsageKeys whose field is set.
func (u AuxUsage) Payload() map[string]any {
	return setFields([]usageField{
		{"input_tokens", opOptional(u.Input)}, {"output_tokens", opOptional(u.Output)},
		{"cache_read_tokens", opOptional(u.CacheRead)}, {"cache_write_tokens", opOptional(u.CacheWrite)},
		{"reasoning_tokens", opOptional(u.Reasoning)}, {"api_call_count", opOptional(u.Calls)},
		{"estimated_cost_usd", opOptional(u.Estimated)}, {"model", opOptional(u.Model)},
		{"billing_provider", opOptional(u.Provider)}, {"billing_base_url", opOptional(u.BaseURL)}, {"task", u.Task},
	})
}

// usageField is one key of a usage payload and its value, nil when the field is not set
type usageField struct {
	key   string
	value any
}

// setFields returns the payload of the fields whose value is set
func setFields(fields []usageField) map[string]any {
	payload := make(map[string]any, len(fields))
	for _, field := range fields {
		if field.value != nil {
			payload[field.key] = field.value
		}
	}
	return payload
}

// The execution operations of the receipt stream. Each runs inside the receipt transaction after the fences and the replay, so a payload
// check refuses with invalid_params only once the fences have passed.
const (
	// OpFinish ends the execution
	OpFinish = "execution.finish"
	// OpMainUsage records the usage of the model calls of the execution on its session
	OpMainUsage = "usage.main"
	// OpAuxUsage records the usage of an auxiliary model call
	OpAuxUsage = "usage.auxiliary"
	// OpTurnAcquire takes the turn lease of the conversation of the session
	OpTurnAcquire = "turn.acquire"
	// OpTurnRenew moves the expiry of the turn lease the holder has
	OpTurnRenew = "turn.renew"
	// OpTurnCleanup deletes the turn lease a holder has on a session of the same conversation
	OpTurnCleanup = "turn.cleanup"
	// OpChildReserve reserves a subagent execution under the execution. Only ReserveChild runs it, because the store takes the claim of
	// the child apart from the payload
	OpChildReserve = "child.reserve"
)

// ExecutionOperations returns the execution operations Persist runs: every one above but OpChildReserve.
func ExecutionOperations() []string {
	return []string{OpFinish, OpMainUsage, OpAuxUsage, OpTurnAcquire, OpTurnRenew, OpTurnCleanup}
}

// PersistOperations returns the closed table Persist runs: every operation a typed verb of this package sends from its payload alone. The
// operations of the delegation ledger and child.reserve stay out, because their verbs take values the caller reads apart from the
// payload. Persist refuses any other operation as invalid_params before the store opens a transaction.
func PersistOperations() []string {
	return slices.Concat(SessionOperations(), CompressionOperations(), ReadOperations(), CompactionOperations(), ExecutionOperations())
}

// Finish runs execution.finish with {}: the execution becomes terminal, its read receipts are compacted, its live descendants are
// retired with their sessions ended, and the session of a child ends. A resend after that replays the stored {"status": "terminal"}.
func Finish(ctx context.Context, p Producer) error {
	raw, err := Send(ctx, p, OpFinish, map[string]any{})
	if err != nil {
		return err
	}
	fields, err := opFields(OpFinish, raw, "status")
	if err != nil {
		return err
	}
	var status Status
	if err := json.Unmarshal(fields["status"], &status); err != nil {
		return opUnreadable(OpFinish, err)
	}
	if status != StatusTerminal {
		return opUnreadable(OpFinish, fmt.Errorf("the stored status %q is not terminal", string(status)))
	}
	return nil
}

// RecordUsage runs usage.main with the usage payload: the counters and the route of the session move as a delta the store's usage writer
// applies moves them, and Absolute sets the counters without an attribution row. The store refuses a counter outside 0 to UsageCountMax,
// a cost outside 0 to UsageCostMax, a text longer than UsageTextMax characters and a key outside UsageKeys as invalid_params.
func RecordUsage(ctx context.Context, p Producer, usage Usage) error {
	return opVoid(ctx, p, OpMainUsage, usage.Payload())
}

// RecordAuxUsage runs usage.auxiliary with the usage payload: only the attribution row of the task is written, never the counters of
// the session. The store refuses an empty task and the values RecordUsage refuses as invalid_params.
func RecordAuxUsage(ctx context.Context, p Producer, usage AuxUsage) error {
	return opVoid(ctx, p, OpAuxUsage, usage.Payload())
}

// AcquireTurnLease runs turn.acquire with the lease payload and answers whether lease.Holder holds the turn lease of the conversation of
// the session until now plus the TTL. An expired lease, or one whose holder is a process that ended, is taken over. A live lease of the
// same holder answers true and keeps its expiry, and a live lease of another holder answers false. The lease is the one the coordination
// contract serves to the owner's own turns.
func AcquireTurnLease(ctx context.Context, p Producer, lease Lease) (bool, error) {
	return opValue[bool](ctx, p, OpTurnAcquire, lease.Payload())
}

// RenewTurnLease runs turn.renew with the lease payload: the expiry of the turn lease lease.Holder has on the conversation moves to now
// plus the TTL, expired or not, and it answers whether such a lease was there.
func RenewTurnLease(ctx context.Context, p Producer, lease Lease) (bool, error) {
	return opValue[bool](ctx, p, OpTurnRenew, lease.Payload())
}

// CleanupTurnLease runs turn.cleanup with {"target", "holder"}: the turn lease holder has on the conversation of target is deleted. The
// store refuses a target the execution can't read, one outside the lineage of its session from root to tip and its compression chain,
// and a target whose turn lease key differs from that of its session, as permission_denied. The stored result is {"released": true}.
func CleanupTurnLease(ctx context.Context, p Producer, target, holder string) error {
	raw, err := Send(ctx, p, OpTurnCleanup, map[string]any{"target": target, "holder": holder})
	if err != nil {
		return err
	}
	_, err = opFields(OpTurnCleanup, raw, "released")
	return err
}

// Executions is the store side of the worker contract: the ledger of executions and the receipt stream each one writes its session
// through. A refusal is a fault error, commits nothing and leaves the sequence free.
//
// Every verb that takes an Ident runs the receipt transaction. Before the store, Ident.Check, Encode of the payload and an operation
// outside the table of the verb refuse invalid_params. Then, in one transaction and in this order: the epoch fence (stale_epoch); the
// assignment, which refuses a missing execution as not_found, an execution of another session as permission_denied and a generation
// other than that of the row and of the session as stale_generation, and which resolves an identical committed publication still
// addressed to the parent it left onto the current session of the execution; an execution owned by another epoch (stale_epoch); a receipt
// already committed at the sequence, which answers its stored result when its digest is the same, refuses admission_conflict when it
// differs, and refuses stale_generation when the execution ended and compacted it; an execution that is not Writable
// (stale_generation); a sequence other than the last one plus 1 (invalid_params); the operation, which checks its payload
// (invalid_params) and refuses with its own reasons; then the receipt with Digest of the payload, the new last sequence, the status
// running, or terminal for execution.finish, and the revision of the addressed session moved by one when the operation changed durable
// state, always for execution.finish. The digest covers the payload as sent, so a receipt committed from a raw payload replays through a
// typed verb and the other way round.
type Executions interface {
	Receipts
	// Register inserts a registered execution of kind on session under epoch, at sequence 0, keeping SecretDigest of secret. Before the
	// store, an execution id, session id or secret that is not identity text and a kind outside Kinds refuse invalid_params, also under a
	// stale epoch. In one write: the epoch fence; a missing session (not_found); a generation other than that of the session
	// (stale_generation); an existing row of the id answers itself when its session, generation, kind, epoch and secret digest are these,
	// and is admission_conflict otherwise; then over the runtime lineage of the session, idle refuses a queued, started or unknown
	// admission (stale_generation), a live execution refuses (stale_generation), and an unknown admission refuses unknown_execution. A
	// lineage walk past its cap is storage_unavailable. No icebath producer passes idle, which stays for an execution started outside
	// the run loop of its session
	Register(ctx context.Context, epoch authority.Epoch, execution, session string, generation authority.Generation, kind Kind,
		secret string, idle bool) (Record, error)
	// Adopt moves the execution under epoch on proof of its secret: the secret of a registered execution, or the claim of a reserved
	// one. A secret that is not identity text refuses invalid_params before the store. In one write: the epoch fence; the assignment; a
	// terminal execution (stale_generation); a secret that does not prove the stored digest (permission_denied); an admission execution
	// owned by another epoch (stale_epoch), so a late handshake can't revive an input that takeover left unknown; then the one started or
	// unknown admission linked to the session at the generation and the old epoch moves to epoch as started, where two linked admissions
	// are admission_conflict, and the execution becomes running under epoch
	Adopt(ctx context.Context, epoch authority.Epoch, execution, session string, generation authority.Generation,
		secret string) (Record, error)
	// ReserveAdmission reserves AdmissionExecution of an admission that reserve.Epoch started. In one write: the epoch fence; the
	// admission, live or retired (not_found); an admission not started under the epoch (producer_not_started); a stored principal that
	// does not belong to reserve.Principal under reserve.Owner (permission_denied); a target whose generation differs from that of the
	// admission (stale_generation, and not_found for a missing target); the physical target of the admission, where a bad binding is
	// storage_unavailable; an existing execution of that id (admission_conflict); a live execution on the physical target
	// (stale_generation). Then the physical target takes the generation of the admission and joins its lineage when it differs from the
	// target, and a registered compute execution is inserted keeping SecretDigest of the scope claim for reserve.Claimant(). It answers
	// the scope with the epoch
	ReserveAdmission(ctx context.Context, reserve Reserve) (Scope, error)
	// ClaimTurn starts the root turn of an admitted input in one write: the claim of authority.Admissions.Claim on session under
	// reserve.Epoch with gate and the head HeadAt(reserve.Admission), which moves the generation of session; then, once it claimed,
	// the reservation of ReserveAdmission for reserve with an execution of kind, and the adoption of that execution under reserve.Epoch
	// with the claim of its scope for reserve.Claimant(), so it runs. The checks of ReserveAdmission before the store and a kind outside
	// Kinds refuse invalid_params first. A claim that claims nothing answers nil with whether the head moved and reserves nothing, and a
	// refusal of the reservation or the adoption leaves the input queued as it was. It answers the claim and the scope
	ClaimTurn(ctx context.Context, reserve Reserve, session string, kind Kind, gate authority.Gate) (*authority.ClaimedAdmission, bool,
		Scope, error)
	// StartTurn starts a root turn that no admission holds, one the process issues itself, in one write: identity checks of Register
	// before the store; the epoch fence; a missing session (not_found); an execution id taken (admission_conflict); the owner check; a
	// registered or running execution or a started input across the runtime lineage of session (session_busy); then the generation of
	// session moves by one and execution is inserted registered with kind at that generation under epoch, keeping SecretDigest of
	// secret. Work of the conversation that was cut short does not hold it back: such a turn runs past it, and a turn that ends well
	// resolves it. It answers the record
	StartTurn(ctx context.Context, epoch authority.Epoch, execution, session string, kind Kind, secret string) (Record, error)
	// LoseReservation revokes a reserved execution whose goroutine ended before its first write, under the epoch that reserved it. In one
	// write: the epoch fence; the admission (not_found); an admission not started under epoch at generation, and an execution that is
	// missing or at another generation or epoch (stale_generation). The execution becomes terminal with its read receipts compacted and
	// its children retired, the admission becomes unknown so it is never run again on its own, and the revision of the target moves by one
	LoseReservation(ctx context.Context, epoch authority.Epoch, admission, execution string, generation authority.Generation) error
	// ReserveChild runs child.reserve on the stream of at.Execution with payload as sent, ReservePayload with a secret of ChildSecretMin
	// to ChildSecretMax characters, which the store checks after the fences and the replay (invalid_params). The digest covers that payload
	// alone, and claim is taken as given. A code from ChildClaim.Refuses is a committed receipt that answers the code, not an error.
	// Otherwise a subagent session is made under claim.Profile, with at.Session as its parent, the subagent relation and the row facts
	// of the claim, and a running child execution ChildExecution of at.Execution at generation 0 under at.Epoch keeping SecretDigest of
	// the claim of its scope for claim.Principal
	ReserveChild(ctx context.Context, at Ident, payload json.RawMessage, claim ChildClaim) (ChildReservation, error)
	// Persist runs one operation of PersistOperations from its payload as sent and answers the stored result, the shape the typed verbs
	// read, {"value": ...} for most operations. An operation outside that table is invalid_params before the store. A compression.publish
	// that its own preconditions refuse is fault.CompressionPublishRefused on at.Session
	Persist(ctx context.Context, at Ident, operation string, payload json.RawMessage) (json.RawMessage, error)
	// Ledger runs one operation of DelegationOperations on the stream of at.Execution with payload as sent and answers the stored result.
	// process is the verified identity of the process the write comes from, apart from the payload and the digest: Process.Check refuses
	// a malformed identity first, before the payload, the fences and the replay. A payload that is not a JSON object is invalid_params
	// before the fences
	Ledger(ctx context.Context, at Ident, process Process, operation string, payload json.RawMessage) (json.RawMessage, error)
	// VerifyClaim is the claim check the owner runs on each request of an execution, after PublicationTarget resolved the session. It is
	// one read without an epoch fence or a session counter: a missing execution (not_found), an execution assigned to another session
	// (permission_denied), a generation other than that of the row (stale_generation), and a secret that does not prove the stored
	// digest (permission_denied, or invalid_params when it is not identity text). It answers the record, terminal included
	VerifyClaim(ctx context.Context, execution, session string, generation authority.Generation, secret string) (Record, error)
	// ExecutionSession returns the session the execution is assigned to, and an empty string for an empty id or an id no execution has
	ExecutionSession(ctx context.Context, execution string) (string, error)
	// LiveWorker reports whether any execution in the store is not terminal
	LiveWorker(ctx context.Context) (bool, error)
	// PendingEvent is the one read after a completion commits, without a receipt or an epoch: the ownership of the delegation by the
	// execution and the session (not_found, permission_denied), then the stored completion event while its delivery is pending, and null
	// otherwise, which DecodeEvent reads
	PendingEvent(ctx context.Context, execution, session, delegation string) (json.RawMessage, error)
}
