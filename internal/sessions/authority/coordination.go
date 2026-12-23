package authority

import (
	"cmp"
	"context"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Coordination manages cross-process session state stored in the database: compression locks, turn leases, hygiene failure streaks,
// chat handoffs, and the background delegation ledger. Lock/lease holders use LeaseHolder("<process>:<work>"), and entries from exited
// processes are reclaimed early, while other holder strings wait for TTL expiry. Zero time values use the store's clock.
// Delegation ledger methods are profile-scoped and validate profile, delegation_id, and claim_id via Identity.
type Coordination interface {
	// TryCompressionLock acquires or refreshes the compression lock on session for holder until ttl from now, returning true on success.
	// Expired or dead-process locks are cleared first, while existing live locks for holder preserve their expiry.
	TryCompressionLock(ctx context.Context, session, holder string, ttl time.Duration) (bool, error)
	// RefreshCompressionLock extends session's lock to ttl from now if owned by holder (even if expired), returning whether it updated.
	RefreshCompressionLock(ctx context.Context, session, holder string, ttl time.Duration) (bool, error)
	// ReleaseCompressionLock deletes session's lock if owned by holder, returning fault.ErrReplaced only if the store file was replaced.
	ReleaseCompressionLock(ctx context.Context, session, holder string) error
	// CompressionLockHolder returns the current non-expired lock holder on session, or "" if unlocked.
	CompressionLockHolder(ctx context.Context, session string) (string, error)

	// TryTurnLease acquires the conversation turn lease for session and holder (minimum TurnLeaseMinTTL), purging stale expired leases.
	// Returns fault.ErrContention if the write exceeds patience.
	TryTurnLease(ctx context.Context, session, holder string, ttl, patience time.Duration) (bool, error)
	// RefreshTurnLease extends the conversation lease for holder to ttl from now (minimum TurnLeaseMinTTL), returning whether it updated.
	RefreshTurnLease(ctx context.Context, session, holder string, ttl, patience time.Duration) (bool, error)
	// ReleaseTurnLease deletes the conversation lease if owned by holder, whether expired or active.
	ReleaseTurnLease(ctx context.Context, session, holder string) error
	// TurnLeaseExpiry returns the committed expiry of holder's lease on session's conversation, or zero if not active.
	TurnLeaseExpiry(ctx context.Context, session, holder string) (time.Time, error)
	// ActiveTurnLeases returns conversation IDs with live leases owned by running processes (filtered by profile when non-empty).
	ActiveTurnLeases(ctx context.Context, profile string) []string

	// IncrementHygiene atomically increments and returns the failed cleanup streak for key (returning 1 when key is empty).
	IncrementHygiene(ctx context.Context, key string) (int, error)
	// ResetHygiene clears the failed cleanup streak for key.
	ResetHygiene(ctx context.Context, key string) error
	// HygieneStreaks returns a map of chat keys prefixed by namespace to their consecutive failed cleanup counts.
	HygieneStreaks(ctx context.Context, namespace string) (map[string]int, error)

	// RequestHandoff queues a handoff to platform when no handoff is pending or running, optionally checking CheckHandoffSettled first.
	RequestHandoff(ctx context.Context, session, platform string, settled bool) (bool, error)
	// CheckHandoffSettled fails with *fault.HandoffUnsettled if session's lineage has pending/unknown admissions, workers, or live leases,
	// pruning expired or dead-process locks and leases on success.
	CheckHandoffSettled(ctx context.Context, session string) error
	// ClaimHandoff atomically transitions a pending handoff for session to running owned by this process.
	ClaimHandoff(ctx context.Context, session string) (bool, error)
	// ClaimHandoffs claims all pending handoffs for profile and platform owned by exited processes or unowned, oldest first.
	ClaimHandoffs(ctx context.Context, profile, platform string) ([]string, error)
	// CompleteHandoff marks session's handoff completed and clears any stored error.
	CompleteHandoff(ctx context.Context, session string) error
	// FailHandoff marks session's handoff failed with truncated failure text (restricted to states in only when non-empty).
	FailHandoff(ctx context.Context, session, failure string, only []HandoffStatus) (bool, error)
	// ReturnHandoff returns a claimed handoff back to pending and clears its claimer.
	ReturnHandoff(ctx context.Context, session string) error
	// ReclaimHandoffs resolves running handoffs for profile and platform after their claiming process exited (re-queuing unrouted handoffs, failing routed handoffs).
	ReclaimHandoffs(ctx context.Context, profile, platform, failure string) HandoffReclaim
	// Handoff returns session's handoff state, or nil if absent or unreadable.
	Handoff(ctx context.Context, session string) *HandoffState
	// PendingHandoffs returns pending handoffs ordered oldest first (for profile, or all profiles when empty).
	PendingHandoffs(ctx context.Context, profile string) []PendingHandoff
	// HasPendingHandoffs reports whether any session in profile (or any profile when empty) has a pending handoff.
	HasPendingHandoffs(ctx context.Context, profile string) (bool, error)

	// DispatchDelegation records or replaces a running background unit in profile, rejecting IDs owned by other profiles with admission_conflict.
	DispatchDelegation(ctx context.Context, profile string, dispatch DelegationDispatch) error
	// CompleteDelegation stores the completion state, timestamp, redacted event/result, and delivery status for a delegation unit.
	CompleteDelegation(ctx context.Context, profile string, completion DelegationCompletion) error
	// RecordUnitChild merges a redacted child result entry by task_index into a running unit's partial result object.
	RecordUnitChild(ctx context.Context, profile, delegation string, entry *jsonx.Object) error
	// RecoverDelegations atomically applies subagent recoveries and transitions expected-state delegations to unknown at boot.
	RecoverDelegations(ctx context.Context, profile string, recoveries []DelegationRecovery, subagents []SubagentRecovery,
		limits *SubagentLimits) (int, error)
	// PruneDelegations enforces retention and row caps (DelegationRetention, DelegationMaxTerminal, DelegationMaxPending) for profile.
	// Units referenced by pending resumable or expired subagent records are exempt from retention and DelegationMaxTerminal pruning.
	PruneDelegations(ctx context.Context, profile string) error
	// TakeReplayable returns finished rows with pending deliveries and events, dropping completions older than DelegationReplayMaxAge.
	TakeReplayable(ctx context.Context, profile string) ([]PendingCompletion, error)
	// SweepOrphans drops exhausted or expired orphan deliveries and returns selected replayable completions for delivery.
	SweepOrphans(ctx context.Context, profile string, sweep OrphanSweep) ([]PendingCompletion, error)
	// ClaimDelivery claims a pending completion (or overrides a stale claim) for claim, incrementing Attempts.
	ClaimDelivery(ctx context.Context, profile, delegation, claim string) (bool, error)
	// ReleaseDelivery clears claim on a pending completion or marks it dropped once DelegationMaxDeliveries attempts are spent.
	ReleaseDelivery(ctx context.Context, profile, delegation, claim string) (bool, error)
	// DeferDelivery clears claim on a pending completion and refunds one spent attempt (clamped at 0).
	DeferDelivery(ctx context.Context, profile, delegation, claim string) (bool, error)
	// DropDelivery marks a pending completion under claim as DeliveryDropped and clears its claim.
	DropDelivery(ctx context.Context, profile, delegation, claim string) (bool, error)
	// CompleteDelivery marks a pending completion under claim as DeliveryDelivered, stamping Delivered and clearing its claim.
	CompleteDelivery(ctx context.Context, profile, delegation, claim string) (bool, error)
	// MarkDelivered marks a unit as DeliveryDelivered without checking or clearing Claim, returning whether the row changed.
	MarkDelivered(ctx context.Context, profile, delegation string) (bool, error)
	// ReopenCompletion returns a delivered completion with an event to pending (or drops it if exhausted/expired).
	ReopenCompletion(ctx context.Context, profile, delegation string) (*PendingCompletion, error)
	// DeleteDelegation deletes a delegation row regardless of state.
	DeleteDelegation(ctx context.Context, profile, delegation string) error
	// ReviseDelegation compares-and-swaps record on expected Updated timestamp, updating Updated on success.
	ReviseDelegation(ctx context.Context, profile, delegation string, record *jsonx.Object, expected time.Time) (bool, error)
	// ForgetDelegation deletes a delegation row if its Updated timestamp still matches expected.
	ForgetDelegation(ctx context.Context, profile, delegation string, expected time.Time) (bool, error)
	// MoveDelegations moves all delegation ledger rows from profile from to profile to, returning the moved count.
	MoveDelegations(ctx context.Context, from, to string) (int, error)

	// Delegation returns the delegation row for id in profile, or nil if absent.
	Delegation(ctx context.Context, profile, delegation string) (*Delegation, error)
	// Delegations returns all delegation rows for profile ordered by dispatch time then ID.
	Delegations(ctx context.Context, profile string) ([]Delegation, error)
	// DelegationProfiles returns sorted distinct profiles containing ledger rows.
	DelegationProfiles(ctx context.Context) ([]string, error)
	// InflightDelegations returns all running delegation rows for profile.
	InflightDelegations(ctx context.Context, profile string) ([]Delegation, error)
	// FinishedDelegations returns up to query.Most() finished delegations matching UISession or Parent within DelegationFailureWindow.
	FinishedDelegations(ctx context.Context, profile string, query FinishedQuery) ([]Delegation, error)
	// HasReplayable reports whether TakeReplayable would return or drop any row in profile.
	HasReplayable(ctx context.Context, profile string) (bool, error)
	// OrphanOwners returns distinct owner process keys (or "" for unowned rows) of orphan candidates at now.
	OrphanOwners(ctx context.Context, profile string, now time.Time) ([]string, error)
	// Orphans returns pending-delivery finished rows untouched for DelegationOrphanStale with no active claim.
	Orphans(ctx context.Context, profile string, now time.Time) ([]OrphanCompletion, error)
	// OrphanOffers returns the replayable completions SweepOrphans would select without mutating the store.
	OrphanOffers(ctx context.Context, profile string, sweep OrphanSweep) ([]PendingCompletion, error)
	// AdmittedCompletion returns the completion ReopenCompletion would reopen without mutating the store.
	AdmittedCompletion(ctx context.Context, profile, delegation string) (*PendingCompletion, error)
}

// HandoffStatus represents the stored status of a session handoff to a chat platform.
type HandoffStatus string

const (
	// HandoffPending waits for a connected process to claim the handoff.
	HandoffPending HandoffStatus = "pending"
	// HandoffRunning is actively being transferred by the claiming process.
	HandoffRunning HandoffStatus = "running"
	// HandoffCompleted indicates the session moved to the chat platform.
	HandoffCompleted HandoffStatus = "completed"
	// HandoffFailed indicates the handoff failed and recorded an error.
	HandoffFailed HandoffStatus = "failed"
)

// HandoffStatuses returns all valid handoff statuses in lifecycle order.
func HandoffStatuses() []HandoffStatus {
	return []HandoffStatus{HandoffPending, HandoffRunning, HandoffCompleted, HandoffFailed}
}

// Valid reports whether s is in HandoffStatuses.
func (s HandoffStatus) Valid() bool { return slices.Contains(HandoffStatuses(), s) }

// Check returns nil if s is valid, or an invalid_params refusal for field.
func (s HandoffStatus) Check(field string) error {
	if s.Valid() {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, field, "invalid handoff state")
}

// Requestable reports whether a new handoff may be requested in state s (empty, completed, or failed).
func (s HandoffStatus) Requestable() bool {
	return s == "" || s == HandoffCompleted || s == HandoffFailed
}

// HandoffState stores a session's handoff status, target platform, and last error.
type HandoffState struct {
	State    HandoffStatus
	Platform string
	Error    string
}

// PendingHandoff stores metadata for a queued handoff awaiting claim.
type PendingHandoff struct {
	Session  string
	Platform string
	Title    string
	Started  time.Time
}

// HandoffReclaim reports sessions re-queued or failed during ReclaimHandoffs.
type HandoffReclaim struct {
	Requeued []string
	Failed   []string
}

// HandoffErrorMax caps stored handoff error length in characters.
const HandoffErrorMax = 500

// HandoffError normalizes failure to valid UTF-8 truncated to HandoffErrorMax runes.
func HandoffError(failure string) string { return coordChars(StoredText(failure), HandoffErrorMax) }

// DelegationState represents the execution state of a background unit in the delegation ledger.
type DelegationState string

const (
	// DelegationRunning indicates the unit is actively running.
	DelegationRunning DelegationState = "running"
	// DelegationStalling indicates the unit went quiet and is in its stall grace period.
	DelegationStalling DelegationState = "stalling"
	// DelegationCompleted indicates all tasks in the unit finished.
	DelegationCompleted DelegationState = "completed"
	// DelegationError indicates the unit ended with an error.
	DelegationError DelegationState = "error"
	// DelegationFailed indicates a failed completion (such as a gave-up promised auto-resume).
	DelegationFailed DelegationState = "failed"
	// DelegationFailure indicates the unit run failed before reporting.
	DelegationFailure DelegationState = "failure"
	// DelegationTimeout indicates the unit exceeded its execution time limit.
	DelegationTimeout DelegationState = "timeout"
	// DelegationInterrupted indicates the unit was stopped by a user or parent session.
	DelegationInterrupted DelegationState = "interrupted"
	// DelegationStalled indicates the unit remained quiet past its stall grace period.
	DelegationStalled DelegationState = "stalled"
	// DelegationUnknown indicates the worker process exited while the unit was running.
	DelegationUnknown DelegationState = "unknown"
)

// DelegationStates returns all delegation states in schema order.
func DelegationStates() []DelegationState {
	return []DelegationState{DelegationRunning, DelegationStalling, DelegationCompleted, DelegationError, DelegationFailed,
		DelegationFailure, DelegationTimeout, DelegationInterrupted, DelegationStalled, DelegationUnknown}
}

// CompletionStates returns states accepted in worker completion reports.
func CompletionStates() []DelegationState {
	return []DelegationState{DelegationCompleted, DelegationError, DelegationInterrupted, DelegationStalled, DelegationUnknown}
}

// Valid reports whether s is in DelegationStates.
func (s DelegationState) Valid() bool { return slices.Contains(DelegationStates(), s) }

// Check returns nil if s is valid, or an invalid_params refusal for field.
func (s DelegationState) Check(field string) error {
	if s.Valid() {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, field, "invalid delegation state")
}

// Finished reports whether s is any terminal/non-running state (all states except DelegationRunning).
func (s DelegationState) Finished() bool { return s != DelegationRunning }

// Completion reports whether s is in CompletionStates.
func (s DelegationState) Completion() bool { return slices.Contains(CompletionStates(), s) }

// DeliveryState represents parent delivery status for a finished delegation unit.
type DeliveryState string

const (
	// DeliveryPending is awaiting delivery to the parent session.
	DeliveryPending DeliveryState = "pending"
	// DeliveryDelivered was delivered to the parent (or recorded as pre-delivered for auto-resume).
	DeliveryDelivered DeliveryState = "delivered"
	// DeliveryDropped exhausted retries or aged out without delivery.
	DeliveryDropped DeliveryState = "dropped"
)

// DeliveryStates returns all delivery states in schema order.
func DeliveryStates() []DeliveryState {
	return []DeliveryState{DeliveryPending, DeliveryDelivered, DeliveryDropped}
}

// CompletionDeliveries returns delivery states valid when recording a completion (pending or delivered).
func CompletionDeliveries() []DeliveryState {
	return []DeliveryState{DeliveryPending, DeliveryDelivered}
}

// Valid reports whether d is in DeliveryStates.
func (d DeliveryState) Valid() bool { return slices.Contains(DeliveryStates(), d) }

// Check returns nil if d is valid, or an invalid_params refusal for field.
func (d DeliveryState) Check(field string) error {
	if d.Valid() {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, field, "invalid delivery state")
}

// completion validates d for completion recording, defaulting empty to DeliveryPending.
func (d DeliveryState) completion() (DeliveryState, error) {
	d = cmp.Or(d, DeliveryPending)
	if !slices.Contains(CompletionDeliveries(), d) {
		return "", fault.Refuse(fault.ReasonInvalidParams, "delivery", "completion delivery must be pending or delivered")
	}
	return d, nil
}

// Delegation ledger limits and retention periods.
const (
	// DelegationMaxDeliveries caps claim attempts before a completion delivery becomes dropped.
	DelegationMaxDeliveries = 8
	// DelegationClaimStale is how long a delivery claim blocks other claimants before takeover.
	DelegationClaimStale = 5 * time.Minute
	// DelegationReplayMaxAge is the age past which pending completions are dropped without re-offering.
	DelegationReplayMaxAge = 48 * time.Hour
	// DelegationOrphanStale is the inactivity threshold before pending-delivery rows are considered orphans.
	DelegationOrphanStale = time.Minute
	// DelegationRetention is how long delivered rows remain after their last update before pruning.
	DelegationRetention = 7 * 24 * time.Hour
	// DelegationMaxTerminal caps retained finished rows per profile (delivered rows pruned first).
	DelegationMaxTerminal = 50
	// DelegationMaxPending caps retained pending-delivery finished rows per profile.
	DelegationMaxPending = 1000
	// DelegationFailureWindow is the lookback window for FinishedDelegations.
	DelegationFailureWindow = 24 * time.Hour
	// DelegationFinishedLimit is the default limit for FinishedDelegations when Query.Limit <= 0.
	DelegationFinishedLimit = 20
	// LedgerPatience is the store contention timeout for delegation ledger and delivery obligation operations.
	LedgerPatience = 10 * time.Second
)

// DelegationTaskKeys returns allowed task payload keys for a delegation dispatch.
func DelegationTaskKeys() []string {
	return []string{"goal", "goals", "context", "toolsets", "role", "model", "is_batch", "task_indexes"}
}

// DelegationRouteKeys maps completion event route keys to ledger column names.
func DelegationRouteKeys() map[string]string {
	return map[string]string{
		"session_key":          "origin_session",
		"parent_session_id":    "parent_session_id",
		"origin_ui_session_id": "origin_ui_session_id",
		"origin_session_id":    "origin_session_id",
	}
}

// DelegationEventKeys returns all allowed keys on a worker completion event.
func DelegationEventKeys() []string {
	return slices.Concat(DelegationTaskKeys(),
		[]string{"session_key", "parent_session_id", "origin_ui_session_id", "origin_session_id"},
		[]string{"type", "delegation_id", "status", "completed_at", "dispatched_at", "summary", "error", "api_calls", "duration_seconds",
			"total_duration_seconds", "results", "live_transcripts", "group", "exit_reason", "stalled_after_quiet_seconds",
			"stall_threshold_seconds", "stall_phase", "stall_grace_seconds"})
}

// Delegation represents a row in the delegation ledger.
type Delegation struct {
	ID      string
	Profile string
	// SessionKey is the origin chat key (origin_session); UISession, Parent, and OriginSession identify originating sessions.
	SessionKey    string
	UISession     string
	Parent        string
	OriginSession string
	State         DelegationState
	Dispatched    time.Time
	// Completed is zero while running.
	Completed time.Time
	// Updated advances on every write and is checked by RecoverDelegations, ReviseDelegation, and ForgetDelegation.
	Updated  time.Time
	Task     any
	Event    any
	Result   any
	Record   *jsonx.Object
	Delivery DeliveryState
	Attempts int
	// Delivered is the timestamp when the delivery was marked delivered.
	Delivered time.Time
	// Owner is the owning process key, and Execution is the dispatching worker execution ID.
	Owner     string
	Execution string
	// Claim is the active delivery claim token and Claimed its acquisition timestamp.
	Claim   string
	Claimed time.Time
}

// Check validates ID, Attempts >= 0, and Delivery on d.
func (d *Delegation) Check() error {
	switch {
	case d.ID == "":
		return fault.Refuse(fault.ReasonInvalidParams, "delegation_id", "delegation_id is empty")
	case d.Attempts < 0:
		return fault.Refuse(fault.ReasonInvalidParams, "delivery_attempts", "delivery_attempts cannot be negative")
	}
	return d.Delivery.Check("delivery_state")
}

// DelegationDispatch stores inputs for DispatchDelegation (zero Dispatched uses store clock, and nil Record stores {}).
type DelegationDispatch struct {
	ID            string
	SessionKey    string
	UISession     string
	Parent        string
	OriginSession string
	Dispatched    time.Time
	Owner         string
	Task          any
	Record        *jsonx.Object
}

// Check validates d.ID using Identity("delegation_id", d.ID).
func (d DelegationDispatch) Check() error { return Identity("delegation_id", d.ID) }

// DelegationCompletion stores inputs for CompleteDelegation (zero Completed uses store clock, and empty Delivery defaults to DeliveryPending).
type DelegationCompletion struct {
	ID        string
	State     DelegationState
	Completed time.Time
	Event     any
	Result    any
	Delivery  DeliveryState
}

// Check validates ID, State, and Delivery before writing.
func (c DelegationCompletion) Check() error {
	if err := Identity("delegation_id", c.ID); err != nil {
		return err
	}
	if err := c.State.Check("state"); err != nil {
		return err
	}
	_, err := c.Delivery.completion()
	return err
}

// Deliver returns Delivery, defaulting empty to DeliveryPending.
func (c DelegationCompletion) Deliver() DeliveryState { return cmp.Or(c.Delivery, DeliveryPending) }

// DelegationRecovery specifies a boot-time transition to DelegationUnknown if ExpectedState and ExpectedUpdated still match.
type DelegationRecovery struct {
	ID              string
	ExpectedState   DelegationState
	ExpectedUpdated time.Time
	Completed       time.Time
	Event           any
	Result          any
	Delivery        DeliveryState
}

// Check validates ID and Delivery before writing.
func (r DelegationRecovery) Check() error {
	if err := Identity("delegation_id", r.ID); err != nil {
		return err
	}
	_, err := r.Delivery.completion()
	return err
}

// Deliver returns Delivery, defaulting empty to DeliveryPending.
func (r DelegationRecovery) Deliver() DeliveryState { return cmp.Or(r.Delivery, DeliveryPending) }

// PendingCompletion stores a decoded completion event and timestamps queued for parent delivery.
type PendingCompletion struct {
	ID         string
	Event      any
	Completed  time.Time
	Dispatched time.Time
}

// OrphanCompletion identifies a stale pending-delivery row inspected by the caller's orphan sweep.
type OrphanCompletion struct {
	ID      string
	Owner   string
	Updated time.Time
}

// OrphanSweep specifies caller-evaluated owner liveness and exclusion sets for SweepOrphans and OrphanOffers.
type OrphanSweep struct {
	Now     time.Time
	Exclude []string
	Dead    []string
	Lost    []string
}

// Selected reports whether the sweep should reclaim id owned by owner (always true for Lost, or Dead non-Excluded rows).
func (s OrphanSweep) Selected(id, owner string) bool {
	return slices.Contains(s.Lost, id) || !slices.Contains(s.Exclude, id) && slices.Contains(s.Dead, owner)
}

// FinishedQuery selects finished rows for FinishedDelegations matching UISession or Parent within DelegationFailureWindow before Now.
type FinishedQuery struct {
	UISession string
	Parent    string
	Limit     int
	Now       time.Time
}

// Most returns Limit, or DelegationFinishedLimit when Limit <= 0.
func (q FinishedQuery) Most() int {
	if q.Limit <= 0 {
		return DelegationFinishedLimit
	}
	return q.Limit
}

// coordChars truncates text to at most limit runes.
func coordChars(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	count := 0
	for at := range text {
		if count == limit {
			return text[:at]
		}
		count++
	}
	return text
}
