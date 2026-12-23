package workers

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// Kind identifies the producer type of an execution.
type Kind string

// Supported producer kinds. Any other value returns invalid_params.
const (
	// KindCron is an execution started by the scheduler.
	KindCron Kind = "cron"
	// KindChild is a subagent reserved by a parent on its receipt stream.
	// When its owning process exits, takeover terminates the child and its session.
	KindChild Kind = "child"
	// KindCompute is a session turn or run without a dedicated producer kind.
	KindCompute Kind = "compute"
	// KindKanban is an execution started by a kanban dispatch.
	KindKanban Kind = "kanban"
)

// Kinds returns all valid producer kinds.
func Kinds() []Kind {
	return []Kind{KindCron, KindChild, KindCompute, KindKanban}
}

// Check returns nil if k is a valid Kind, or invalid_params otherwise.
func (k Kind) Check() error {
	if slices.Contains(Kinds(), k) {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, "kind", "kind must be cron, child, compute, or kanban")
}

// Status represents the lifecycle state of an execution.
type Status string

// Supported execution statuses.
const (
	// StatusRegistered is a newly registered execution with no receipts and no adoption yet.
	StatusRegistered Status = "registered"
	// StatusRunning is an execution that has been adopted or has written a receipt.
	StatusRunning Status = "running"
	// StatusUnknown is an execution with a process that exited mid-run, blocking session inputs until adopted or resolved.
	StatusUnknown Status = "unknown"
	// StatusTerminal is a completed or terminated execution.
	StatusTerminal Status = "terminal"
)

// Statuses returns all valid execution statuses.
func Statuses() []Status {
	return []Status{StatusRegistered, StatusRunning, StatusUnknown, StatusTerminal}
}

// Check returns nil if s is a valid Status, or invalid_params otherwise.
func (s Status) Check() error {
	if slices.Contains(Statuses(), s) {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, "status", "status must be registered, running, unknown, or terminal")
}

// Live reports whether s is non-terminal and still owns its session.
func (s Status) Live() bool {
	return s != StatusTerminal
}

// Writable reports whether an execution in status s can accept a new receipt.
func (s Status) Writable() bool {
	return s == StatusRegistered || s == StatusRunning
}

// Record represents an execution stored in the ledger. Its secret digest is never returned.
type Record struct {
	Execution string
	// Session is the assigned session ID, which only compression publication updates.
	Session string
	Kind    Kind
	// Epoch is the owning process epoch.
	Epoch authority.Epoch
	// Generation is the fenced turn generation for the session.
	Generation authority.Generation
	Status     Status
	// Sequence is the latest committed receipt sequence, or 0 before the first receipt.
	Sequence int64
}

// Check validates that Kind, Status, and Sequence are valid for a stored Record.
func (r Record) Check() error {
	if err := r.Kind.Check(); err != nil {
		return err
	}
	if err := r.Status.Check(); err != nil {
		return err
	}
	if r.Sequence < 0 {
		return fault.Refuse(fault.ReasonInvalidParams, "last_sequence", "last_sequence must be at least 0")
	}
	return nil
}

// Scope contains the private bootstrap state of a reserved execution, including its secret.
// Never expose a Scope on client event streams.
type Scope struct {
	// Profile is the execution profile name.
	Profile string
	// Session is the assigned session ID.
	Session   string
	Execution string
	// Generation is the fenced turn generation (0 when the execution is a child).
	Generation authority.Generation
	// PID and Birth identify the verified host process (PID and Unix start time in seconds).
	PID   int
	Birth float64
	// Secret is the caller-minted execution secret.
	Secret string
	// Epoch is the epoch that reserved the execution.
	Epoch authority.Epoch
}

// Claim computes the session-scoped fingerprint over the scope fields and principal (excluding Epoch).
// The store stores this claim's SecretDigest so Adopt and VerifyClaim validate against it.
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

// Reserve requests a private compute execution for an admission started under Epoch.
type Reserve struct {
	Epoch     authority.Epoch
	Admission string
	// Principal is the producer principal, which must own the admission under Owner.
	Principal authority.Principal
	Profile   string
	PID       int
	Birth     float64
	Secret    string
	// Owner validates whether the stored admission principal belongs to Principal. Nil requires exact equality.
	Owner *authority.OwnerRule
	// Subject overrides Principal as the authenticated claimant when non-empty.
	Subject authority.Principal
}

// Claimant returns Subject if set, or Principal otherwise.
func (r Reserve) Claimant() authority.Principal {
	if r.Subject != "" {
		return r.Subject
	}
	return r.Principal
}

// Child identifies a reserved subagent execution on the wire.
type Child struct {
	Session    string               `json:"session_id"`
	Execution  string               `json:"execution_id"`
	Generation authority.Generation `json:"generation"`
}

// ChildReservation is the committed result of child.reserve (either Child or Refused).
type ChildReservation struct {
	Refused string `json:"refused,omitempty"`
	Child   *Child `json:"child,omitempty"`
}

// Error codes returned by child.reserve when ChildClaim limits are exceeded.
const (
	// RefusedDepth indicates the child exceeds the maximum delegation depth.
	RefusedDepth = "delegation_depth_exceeded"
	// RefusedCapacity indicates the parent already has the maximum number of live direct children.
	RefusedCapacity = "delegation_capacity"
)

// ChildSecretMin and ChildSecretMax bound the length of a child.reserve secret.
const (
	ChildSecretMin = 16
	ChildSecretMax = 256
)

// ReservePayload returns the child.reserve payload {"secret": secret} covered by the receipt digest.
func ReservePayload(secret string) map[string]any {
	return map[string]any{"secret": secret}
}

// ChildClaim supplies host-verified inputs and limits for child.reserve outside the receipt digest.
type ChildClaim struct {
	// Profile is the child profile name.
	Profile string
	// PID and Birth identify the verified host process for the child.
	PID   int
	Birth float64
	// Principal is the principal the child authenticates as.
	Principal authority.Principal
	// Subagent, Transcript, Directory, Provider, and Account are owner-only facts for the child session row.
	Subagent, Transcript, Directory, Provider, Account string
	// Children caps live direct children, and Depth caps ChildSeparator depth in child execution IDs.
	Children, Depth int
	// Refused specifies an upfront refusal code (for example, when the parent session is closing).
	Refused string
}

// Refuses returns the refusal code for reserving a child given live direct child count, or "" if allowed.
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

// Scope builds the child Scope for authenticating with secret.
func (c ChildClaim) Scope(child Child, secret string) Scope {
	return Scope{Profile: c.Profile, Session: child.Session, Execution: child.Execution, Generation: child.Generation, PID: c.PID,
		Birth: c.Birth, Secret: secret}
}

// Validation bounds for usage.main and usage.auxiliary values.
const (
	UsageCountMax = 1 << 53
	UsageCostMax  = 1e12
	UsageTextMax  = 4096
)

// UsageKeys and AuxUsageKeys list the permitted keys for usage.main and usage.auxiliary payloads.
var (
	UsageKeys = []string{"input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "reasoning_tokens", "api_call_count",
		"estimated_cost_usd", "actual_cost_usd", "cost_status", "cost_source", "pricing_version", "model", "billing_provider",
		"billing_base_url", "billing_mode", "absolute", "task", "source", "prompt_cache_clock"}
	AuxUsageKeys = []string{"input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "reasoning_tokens",
		"api_call_count", "estimated_cost_usd", "model", "billing_provider", "billing_base_url", "task"}
)

// Usage is the payload for usage.main. Nil fields are omitted so absent keys stay out of the digest.
type Usage struct {
	// Input, Output, CacheRead, CacheWrite, Reasoning, and Calls count tokens and API calls.
	Input, Output, CacheRead, CacheWrite, Reasoning, Calls *int64
	// Estimated and Actual are costs in USD.
	Estimated, Actual *float64
	// CostStatus, CostSource, and Pricing describe cost resolution and pricing table version.
	CostStatus, CostSource, Pricing *string
	// Model, Provider, BaseURL, and Mode identify the model and billing route.
	Model, Provider, BaseURL, Mode *string
	// Absolute overwrites counters instead of incrementing them and skips attribution rows.
	Absolute *bool
	// Task identifies the work item for the attribution row.
	Task *string
	// Source sets the execution surface and backfills unset session and ancestor surfaces.
	Source *string
	// Clock stores the prompt cache clock string, and JSON objects are stamped with the session context generation.
	Clock *string
}

// Payload returns the usage.main wire map containing all non-nil fields.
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

// AuxUsage is the payload for usage.auxiliary. Task is required, and nil optional fields are omitted.
type AuxUsage struct {
	// Task specifies the auxiliary operation (such as title or summary) and must be non-empty.
	Task string
	// Input, Output, CacheRead, CacheWrite, Reasoning, and Calls count tokens and API calls (default 1 when nil).
	Input, Output, CacheRead, CacheWrite, Reasoning, Calls *int64
	// Estimated is the estimated cost in USD.
	Estimated *float64
	// Model, Provider, and BaseURL identify the model and billing route.
	Model, Provider, BaseURL *string
}

// Payload returns the usage.auxiliary wire map containing task and all non-nil fields.
func (u AuxUsage) Payload() map[string]any {
	return setFields([]usageField{
		{"input_tokens", opOptional(u.Input)}, {"output_tokens", opOptional(u.Output)},
		{"cache_read_tokens", opOptional(u.CacheRead)}, {"cache_write_tokens", opOptional(u.CacheWrite)},
		{"reasoning_tokens", opOptional(u.Reasoning)}, {"api_call_count", opOptional(u.Calls)},
		{"estimated_cost_usd", opOptional(u.Estimated)}, {"model", opOptional(u.Model)},
		{"billing_provider", opOptional(u.Provider)}, {"billing_base_url", opOptional(u.BaseURL)}, {"task", u.Task},
	})
}

// usageField pairs a payload key with an optional value.
type usageField struct {
	key   string
	value any
}

// setFields builds a map from fields with non-nil values.
func setFields(fields []usageField) map[string]any {
	payload := make(map[string]any, len(fields))
	for _, field := range fields {
		if field.value != nil {
			payload[field.key] = field.value
		}
	}
	return payload
}

// Execution operations on the receipt stream. Payloads are validated inside the transaction after fences and replay.
const (
	// OpFinish marks the execution terminal.
	OpFinish = "execution.finish"
	// OpMainUsage records model call usage on the session.
	OpMainUsage = "usage.main"
	// OpAuxUsage records auxiliary model call usage.
	OpAuxUsage = "usage.auxiliary"
	// OpTurnAcquire acquires the conversation turn lease for the session.
	OpTurnAcquire = "turn.acquire"
	// OpTurnRenew extends the holder's conversation turn lease.
	OpTurnRenew = "turn.renew"
	// OpTurnCleanup deletes an active turn lease on a session in the same conversation.
	OpTurnCleanup = "turn.cleanup"
	// OpChildReserve reserves a subagent execution under the parent execution via ReserveChild.
	OpChildReserve = "child.reserve"
)

// ExecutionOperations returns all execution operations executed by Persist (excluding OpChildReserve).
func ExecutionOperations() []string {
	return []string{OpFinish, OpMainUsage, OpAuxUsage, OpTurnAcquire, OpTurnRenew, OpTurnCleanup}
}

// PersistOperations returns the complete set of receipt operations handled by Persist.
// Delegation ledger operations and child.reserve are excluded because they accept extra host inputs.
func PersistOperations() []string {
	return slices.Concat(SessionOperations(), CompressionOperations(), ReadOperations(), CompactionOperations(), ExecutionOperations())
}

// Finish runs execution.finish to mark the execution terminal, compact its read receipts, and retire live descendants.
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
		return opUnreadable(OpFinish, fmt.Errorf("stored status %q is not terminal", string(status)))
	}
	return nil
}

// RecordUsage runs usage.main to record main model call usage deltas or absolute values on the session.
func RecordUsage(ctx context.Context, p Producer, usage Usage) error {
	return opVoid(ctx, p, OpMainUsage, usage.Payload())
}

// RecordAuxUsage runs usage.auxiliary to record an auxiliary attribution row without updating session counters.
func RecordAuxUsage(ctx context.Context, p Producer, usage AuxUsage) error {
	return opVoid(ctx, p, OpAuxUsage, usage.Payload())
}

// AcquireTurnLease runs turn.acquire and reports whether lease.Holder owns the conversation turn lease.
func AcquireTurnLease(ctx context.Context, p Producer, lease Lease) (bool, error) {
	return opValue[bool](ctx, p, OpTurnAcquire, lease.Payload())
}

// RenewTurnLease runs turn.renew to extend lease.Holder's turn lease and reports whether it existed.
func RenewTurnLease(ctx context.Context, p Producer, lease Lease) (bool, error) {
	return opValue[bool](ctx, p, OpTurnRenew, lease.Payload())
}

// CleanupTurnLease runs turn.cleanup to delete holder's turn lease on target within the same conversation.
func CleanupTurnLease(ctx context.Context, p Producer, target, holder string) error {
	raw, err := Send(ctx, p, OpTurnCleanup, map[string]any{"target": target, "holder": holder})
	if err != nil {
		return err
	}
	_, err = opFields(OpTurnCleanup, raw, "released")
	return err
}

// Executions is the store contract for worker executions and their receipt streams.
// Refusals return fault errors without committing changes or advancing sequence numbers.
type Executions interface {
	Receipts
	// Register inserts a registered execution under epoch at sequence 0, storing SecretDigest(secret).
	Register(ctx context.Context, epoch authority.Epoch, execution, session string, generation authority.Generation, kind Kind,
		secret string, idle bool) (Record, error)
	// Adopt verifies proof secret/claim and transfers a live or unknown execution to epoch.
	Adopt(ctx context.Context, epoch authority.Epoch, execution, session string, generation authority.Generation,
		secret string) (Record, error)
	// ReserveAdmission reserves AdmissionExecution for an admission started under reserve.Epoch.
	ReserveAdmission(ctx context.Context, reserve Reserve) (Scope, error)
	// ClaimTurn atomically claims an admitted input, reserves its execution, and adopts it to run.
	ClaimTurn(ctx context.Context, reserve Reserve, session string, kind Kind, gate authority.Gate) (*authority.ClaimedAdmission, bool,
		Scope, error)
	// StartTurn starts an un-admitted root turn on session by advancing generation and registering execution.
	StartTurn(ctx context.Context, epoch authority.Epoch, execution, session string, kind Kind, secret string) (Record, error)
	// LoseReservation revokes a reserved execution that exited before its first write, marking the admission unknown.
	LoseReservation(ctx context.Context, epoch authority.Epoch, admission, execution string, generation authority.Generation) error
	// ReserveChild runs child.reserve on at.Execution with raw payload and host-verified claim.
	ReserveChild(ctx context.Context, at Ident, payload json.RawMessage, claim ChildClaim) (ChildReservation, error)
	// Persist runs an operation in PersistOperations on the receipt stream and returns its stored JSON result.
	Persist(ctx context.Context, at Ident, operation string, payload json.RawMessage) (json.RawMessage, error)
	// Ledger runs an operation in DelegationOperations with verified process identity and returns its stored JSON result.
	Ledger(ctx context.Context, at Ident, process Process, operation string, payload json.RawMessage) (json.RawMessage, error)
	// VerifyClaim verifies execution ownership, session assignment, generation, and secret without advancing state.
	VerifyClaim(ctx context.Context, execution, session string, generation authority.Generation, secret string) (Record, error)
	// ExecutionSession returns the session ID assigned to execution, or "" if unknown.
	ExecutionSession(ctx context.Context, execution string) (string, error)
	// LiveWorker reports whether any non-terminal execution exists in the store.
	LiveWorker(ctx context.Context) (bool, error)
	// PendingEvent returns the pending completion event for delegation, or JSON null if none is pending.
	PendingEvent(ctx context.Context, execution, session, delegation string) (json.RawMessage, error)
}
