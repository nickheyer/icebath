package authority

import (
	"cmp"
	"context"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// Coordination is the repository for the work that processes sharing one settings folder coordinate through the store: the compression
// lock on each session, the turn lease on each conversation, the failure streak of the pre-reply cleanup in each chat, the handoff of a
// session to a chat app, and the background delegation ledger. The delivery obligations of chat replies use the same vocabulary
// (ClaimedObligation and the flood helpers) through the host's Deliveries repository, and the subagent records are the Subagents
// repository. Every verb is one transaction or one read, and every process that opens the store sees the same rows.
//
// A lock or lease holder is the text LeaseHolder makes: the process key, a colon and the id of the turn or run. A holder whose process
// the running registry reports gone is reclaimed before its expiry, and a holder in any other form waits for its expiry. A now that is
// the zero time means the clock of the store.
//
// The delegation ledger verbs see only the rows of their profile, as if each profile had a store of its own, so a cap, a sweep and a
// list never reach another profile. Each checks its profile, delegation id and claim id with Identity before it opens a transaction,
// and refuses one that Identity refuses with invalid_params for the field profile, delegation_id or claim_id. A delegation id names one
// row across every profile. The ledger verbs wait at most LedgerPatience for the store. An owner is the process key of the process that
// runs the unit, and an empty owner is a row that no process owns, which a sweep treats as the row of a process that is gone.
type Coordination interface {
	// TryCompressionLock takes the compression lock on the session for holder until ttl from now, in one write. A lock that expired
	// before now, or whose holder's process is gone, is deleted first. It answers true when the lock names holder after the write, and
	// a holder that takes its own live lock again keeps the expiry it had. An empty session answers false with no write, and an empty
	// holder is accepted. A store failure is logged and answers false with a nil error, so the caller skips the summary. A store whose
	// file was replaced returns its error of kind fault.ErrReplaced, so the caller opens the store again.
	TryCompressionLock(ctx context.Context, session, holder string, ttl time.Duration) (bool, error)
	// RefreshCompressionLock sets the expiry of the session's lock to ttl from now while the lock names holder, expired or not, so a
	// holder whose refresh stalled revives its own lock while no one took it. It answers whether it did. An empty session or holder
	// answers false with no write. Failures answer the way they answer for TryCompressionLock.
	RefreshCompressionLock(ctx context.Context, session, holder string, ttl time.Duration) (bool, error)
	// ReleaseCompressionLock deletes the session's lock while it names holder. A lock that is gone or names another holder stays as it
	// is, and an empty session does nothing. A store failure is logged and answers nil, and a replaced store returns its error.
	ReleaseCompressionLock(ctx context.Context, session, holder string) error
	// CompressionLockHolder returns the holder of the session's lock while the lock has not expired, a lock that expires at now
	// included, and an empty string when no such lock exists. An empty session answers an empty string without a read. A store failure
	// returns its error and never reads as no holder.
	CompressionLockHolder(ctx context.Context, session string) (string, error)

	// TryTurnLease takes the turn lease on the conversation of the session for holder until ttl from now, ttl being at least
	// TurnLeaseMinTTL, in one write. The write deletes the leases that expired more than TurnLeaseSweepGrace ago, reads the
	// conversation of the session (its conversation_id, or the session id itself when that is empty or the session does not exist),
	// deletes a lease on that conversation that expired at or before now or whose holder's process is gone, and inserts the lease for
	// holder. It answers true when the lease names holder after the write, and a holder that takes its own live lease again keeps the
	// expiry it had. An empty session or holder answers false with no write. patience is how long the write waits for the store:
	// StorePatience for the usual patience of the store, and zero for one try. A write that waited past its patience returns an error
	// of kind fault.ErrContention, which is no holder, and AcquireTurnLease polls through it.
	TryTurnLease(ctx context.Context, session, holder string, ttl, patience time.Duration) (bool, error)
	// RefreshTurnLease sets the expiry of the conversation lease to ttl from now, ttl being at least TurnLeaseMinTTL, while the lease
	// names holder, expired or not, and answers whether it did. The expiry is taken before the write waits for the store, so it is
	// never earlier than a time the caller read before the call. A lease that another holder took since is not refreshed. An empty
	// session or holder answers false with no write.
	RefreshTurnLease(ctx context.Context, session, holder string, ttl, patience time.Duration) (bool, error)
	// ReleaseTurnLease deletes the conversation lease while it names holder, expired or not. A lease that is gone or names another
	// holder stays as it is, and an empty session or holder does nothing.
	ReleaseTurnLease(ctx context.Context, session, holder string) error
	// TurnLeaseExpiry returns the committed expiry of the lease that holder has on the conversation of the session, and the zero time
	// when holder has none there. An empty session or holder answers the zero time without a read.
	TurnLeaseExpiry(ctx context.Context, session, holder string) (time.Time, error)
	// ActiveTurnLeases returns the conversation ids with a lease that has not expired and whose holder's process still runs. With a
	// profile it returns only the conversations whose sessions belong to that profile. It never fails: a store failure is logged and
	// answers no conversation.
	ActiveTurnLeases(ctx context.Context, profile string) []string

	// IncrementHygiene adds one failed cleanup to the streak of the chat with the key and returns the new streak, in one write, so two
	// processes that count at once see two consecutive values. An empty key answers 1 without a write.
	IncrementHygiene(ctx context.Context, key string) (int, error)
	// ResetHygiene forgets the streak of the chat with the key, after a cleanup shortened the chat. An empty key does nothing.
	ResetHygiene(ctx context.Context, key string) error
	// HygieneStreaks maps each chat key that starts with the namespace and has a streak to its count of failed cleanups in a row.
	HygieneStreaks(ctx context.Context, namespace string) (map[string]int, error)

	// RequestHandoff sets the session to wait for a handoff to the chat app named platform and clears the last handoff error and
	// claimer, while no handoff is in flight: the session has no handoff state, or a completed or failed one. It answers false for a
	// handoff in flight and for a session that does not exist. With settled, the same write first runs the check of
	// CheckHandoffSettled and returns its refusal with nothing written, before the in-flight check, so a failed handoff keeps its error.
	RequestHandoff(ctx context.Context, session, platform string, settled bool) (bool, error)
	// CheckHandoffSettled refuses with *fault.HandoffUnsettled while durable work still owns the runtime lineage of the session: the
	// session, its physical target, its local owner and their compression relatives. The ids are checked in sorted order, each with
	// its admissions and worker executions before its leases. The reason is unknown_execution for an admission or worker execution
	// whose outcome is unknown, and session_busy for a queued or started admission, a registered or running worker execution, or a live
	// turn lease or compression lock on a member that a summary has not closed. Settled admissions are ignored. It runs in a write
	// transaction so it reads what the writer sees. A check that passes deletes the locks and leases of the lineage that are no longer
	// live, expired or held by a process that is gone, the way the guard of a rewrite deletes them, and writes nothing else, and a
	// refusal writes nothing. A session that does not exist passes.
	CheckHandoffSettled(ctx context.Context, session string) error
	// ClaimHandoff moves the waiting handoff of the session to running and records this process as its claimer. Of several claims at
	// once exactly one answers true, and a session that does not wait answers false.
	ClaimHandoff(ctx context.Context, session string) (bool, error)
	// ClaimHandoffs claims for this process every session of the profile that waits for a handoff to the chat app named platform, oldest
	// first, in one write, and returns their ids. A session that another live process owns stays waiting until that process releases it.
	ClaimHandoffs(ctx context.Context, profile, platform string) ([]string, error)
	// CompleteHandoff marks the handoff of the session completed and clears its error, whatever state it is in.
	CompleteHandoff(ctx context.Context, session string) error
	// FailHandoff marks the handoff of the session failed with failure cut by HandoffError, and answers whether a row changed. With only,
	// it changes only a handoff in one of those states: a waiter that gives up passes HandoffPending and leaves a claimed handoff to its
	// claimer, and the claimer of a handoff that stays running past its wait passes HandoffRunning. A state in only outside
	// HandoffStatuses is an invalid_params refusal for field only.
	FailHandoff(ctx context.Context, session, failure string, only []HandoffStatus) (bool, error)
	// ReturnHandoff puts the claimed handoff of the session back to wait and clears its claimer, because the process that moved the
	// session still releases it and the handoff is claimed again once it did.
	ReturnHandoff(ctx context.Context, session string) error
	// ReclaimHandoffs settles, in one write, the running handoffs of the profile to the chat app named platform whose claimer process is
	// gone. A handoff whose session has no route and no chat peer written yet waits again, because nothing was sent and the move can
	// still complete. A handoff whose session has a route or a chat peer fails with failure cut by HandoffError, because the claimer
	// may have sent the turn before it stopped. It never fails: a store failure is logged and answers nothing reclaimed.
	ReclaimHandoffs(ctx context.Context, profile, platform, failure string) HandoffReclaim
	// Handoff returns the handoff state of the session, and nil for a session that does not exist or has no handoff state. It never
	// fails: a store failure is logged and answers nil.
	Handoff(ctx context.Context, session string) *HandoffState
	// PendingHandoffs returns the sessions that wait for a handoff, oldest start first: the sessions of the profile, or of every
	// profile when profile is empty. It never fails: a store failure is logged and answers none.
	PendingHandoffs(ctx context.Context, profile string) []PendingHandoff
	// HasPendingHandoffs reports whether a session of the profile waits for a handoff, a session of any profile when profile is empty.
	HasPendingHandoffs(ctx context.Context, profile string) (bool, error)

	// DispatchDelegation records the background unit as running, its delivery pending with no attempt spent, stamped with its owner and
	// the updated time now, in place of an earlier row of its id in the profile. An id that another profile holds is the
	// admission_conflict refusal for field delegation_id, with nothing written. Refusals of the dispatch's Check come before the write.
	DispatchDelegation(ctx context.Context, profile string, dispatch DelegationDispatch) error
	// CompleteDelegation stores the state, completion time, event, result and delivery of the unit, and stamps the updated time. The
	// caller redacts the event and the result. A completion recorded as delivered is never offered, because every child of its unit
	// waits on a promised automatic resume, which reports on its own. A missing row writes nothing. Refusals of the completion's Check
	// come before the write, with nothing written.
	CompleteDelegation(ctx context.Context, profile string, completion DelegationCompletion) error
	// RecordUnitChild merges the entry for one finished child into the stored partial result of a running unit: the entry replaces
	// a stored entry with the same task_index, and the row stores {"results": [...], "partial": true} and stamps the updated time. The
	// caller redacts entry, and the stored partial is not redacted again. A missing row, or a unit that no longer runs, writes nothing.
	// A nil entry is an invalid_params refusal for field entry.
	RecordUnitChild(ctx context.Context, profile, delegation string, entry *jsonx.Object) error
	// RecoverDelegations is the boot recovery, in one write. First each subagent recovery whose record is still running or claimed and
	// stamped with its owner that is gone is written as given, and limits, when not nil, apply after each; every other one is skipped.
	// Then each delegation recovery whose row still has its ExpectedState and ExpectedUpdated becomes unknown with its event, result,
	// completion time and delivery, and the updated time now; every other one is skipped. It returns how many delegation rows it wrote.
	// Refusals of each recovery's Check come before the write, with nothing written.
	RecoverDelegations(ctx context.Context, profile string, recoveries []DelegationRecovery, subagents []SubagentRecovery,
		limits *SubagentLimits) (int, error)
	// PruneDelegations bounds the finished history of the profile in one write. It deletes the delivered rows not updated within
	// DelegationRetention, then the finished rows past DelegationMaxTerminal, delivered ones first and then the oldest updated, then the
	// finished rows with a pending delivery past DelegationMaxPending, the oldest updated first. A unit that a child owed its report still
	// reports on (the unit of an owed resumable or expired subagent record) stays out of the retention and out of the count and the
	// deletes of the DelegationMaxTerminal cap, because the give-up of that child goes through it. The DelegationMaxPending cap counts and
	// deletes it like any row.
	PruneDelegations(ctx context.Context, profile string) error
	// TakeReplayable returns the completions to offer again after a start, in one write: the finished rows with a pending delivery and
	// an event, by completion time and then id. A completion older than DelegationReplayMaxAge, by its completion time or else its
	// dispatch time, is dropped with its claim cleared and left out.
	TakeReplayable(ctx context.Context, profile string) ([]PendingCompletion, error)
	// SweepOrphans is the orphan sweep, in one write over the candidates that Orphans reads at sweep.Now. A candidate outside sweep.Lost
	// that is in sweep.Exclude, or whose owner is not in sweep.Dead, is skipped. A candidate that spent DelegationMaxDeliveries attempts
	// is dropped with its claim cleared, because its last claimant stopped while it held the final attempt, and a candidate older than
	// DelegationReplayMaxAge is dropped the way TakeReplayable drops it. The rest are returned, for the caller to offer after the commit.
	SweepOrphans(ctx context.Context, profile string, sweep OrphanSweep) ([]PendingCompletion, error)
	// ClaimDelivery claims a pending completion that has no claim, or a claim older than DelegationClaimStale, for claim, spends one
	// attempt and stamps the updated time, and answers whether it did. A missing row answers true with no write, so a completion whose
	// row is gone is still offered once.
	ClaimDelivery(ctx context.Context, profile, delegation, claim string) (bool, error)
	// ReleaseDelivery gives back claim on a pending completion. Once DelegationMaxDeliveries attempts are spent the delivery becomes
	// dropped, and otherwise the claim is cleared; both answer true. A completion under another claim answers false.
	ReleaseDelivery(ctx context.Context, profile, delegation, claim string) (bool, error)
	// DeferDelivery clears claim on a pending completion and refunds the attempt it spent, never below zero, and answers whether it did.
	DeferDelivery(ctx context.Context, profile, delegation, claim string) (bool, error)
	// DropDelivery marks the delivery of a pending completion under claim dropped and clears the claim, and answers whether it did.
	DropDelivery(ctx context.Context, profile, delegation, claim string) (bool, error)
	// CompleteDelivery marks the delivery of a pending completion under claim delivered, stamps its delivery time and clears the claim,
	// and answers whether it did.
	CompleteDelivery(ctx context.Context, profile, delegation, claim string) (bool, error)
	// MarkDelivered marks the delivery of the unit delivered, with its delivery and updated times now, unless it is delivered already.
	// It checks no claim, so a held claim stays stored. It answers whether the row changed.
	MarkDelivered(ctx context.Context, profile, delegation string) (bool, error)
	// ReopenCompletion puts a delivered completion with an event back to pending, in one write, and returns it for the caller to offer
	// after the commit. A delivered completion that spent DelegationMaxDeliveries attempts becomes dropped instead, and a completion
	// older than DelegationReplayMaxAge is dropped once it is pending again; both answer nil, and so do a row that is not delivered and
	// a missing row.
	ReopenCompletion(ctx context.Context, profile, delegation string) (*PendingCompletion, error)
	// DeleteDelegation deletes the row of the unit whatever its state: the cleanup of a dispatch whose unit never started.
	DeleteDelegation(ctx context.Context, profile, delegation string) error
	// ReviseDelegation stores record, the facts icebath keeps about the unit beyond the delivery protocol, while the row still has the
	// updated time expected, and stamps the updated time. It answers false with nothing written when the row moved or is gone, and the
	// caller reads it again. expected is the Updated time of a read of this store, which the store compares with the stored time read
	// back the same way, so equal stored times always compare equal. A nil record stores an empty object.
	ReviseDelegation(ctx context.Context, profile, delegation string, record *jsonx.Object, expected time.Time) (bool, error)
	// ForgetDelegation deletes the row of the unit while it still has the updated time expected, compared the way ReviseDelegation
	// compares it: the move of a unit that owes nothing more to the archive kept with its session. It answers false with nothing
	// deleted when the row moved or is gone.
	ForgetDelegation(ctx context.Context, profile, delegation string, expected time.Time) (bool, error)
	// MoveDelegations moves every ledger row of the profile from to the profile to, for a renamed profile, in one write, and returns how
	// many rows moved.
	MoveDelegations(ctx context.Context, from, to string) (int, error)

	// Delegation returns the row of the unit, or nil when the profile has none with the id.
	Delegation(ctx context.Context, profile, delegation string) (*Delegation, error)
	// Delegations returns every row of the profile, by dispatch time and then id.
	Delegations(ctx context.Context, profile string) ([]Delegation, error)
	// DelegationProfiles returns the profiles that have ledger rows, sorted, so a process that runs the units of every profile visits
	// each of them.
	DelegationProfiles(ctx context.Context) ([]string, error)
	// InflightDelegations returns every running row of the profile: the candidates of RecoverDelegations, each with the updated time
	// its compare reads.
	InflightDelegations(ctx context.Context, profile string) ([]Delegation, error)
	// FinishedDelegations returns the finished rows that match either selector of query and completed within DelegationFailureWindow
	// before query.Now, the newest completion first, at most query.Limit of them. Task and Result are objects in each row: an empty
	// object when the row stores none, text that is not JSON or a value that is not an object. A query with no selector returns no row
	// without a read.
	FinishedDelegations(ctx context.Context, profile string, query FinishedQuery) ([]Delegation, error)
	// HasReplayable reports whether TakeReplayable has a row to return or drop.
	HasReplayable(ctx context.Context, profile string) (bool, error)
	// OrphanOwners returns the distinct owners of the orphan candidates at now, an empty string for the candidates no process owns.
	OrphanOwners(ctx context.Context, profile string, now time.Time) ([]string, error)
	// Orphans returns every orphan candidate at now, by completion time and then id: a finished row with a pending delivery and an
	// event, not updated within DelegationOrphanStale before now, with no claim or a claim older than DelegationClaimStale.
	Orphans(ctx context.Context, profile string, now time.Time) ([]OrphanCompletion, error)
	// OrphanOffers returns what SweepOrphans returns for the same arguments, without its drops, so the caller offers them before the
	// sweep commits.
	OrphanOffers(ctx context.Context, profile string, sweep OrphanSweep) ([]PendingCompletion, error)
	// AdmittedCompletion returns what ReopenCompletion returns, without its write, so the caller offers it before the reopen commits.
	AdmittedCompletion(ctx context.Context, profile, delegation string) (*PendingCompletion, error)
}

// HandoffStatus is the stored state of the handoff of a session to a chat app.
type HandoffStatus string

const (
	// HandoffPending is a handoff that waits for an icebath with the connection to the chat app to claim it
	HandoffPending HandoffStatus = "pending"
	// HandoffRunning is a handoff that an icebath claimed and is carrying out
	HandoffRunning HandoffStatus = "running"
	// HandoffCompleted is a handoff that moved the session to the chat app
	HandoffCompleted HandoffStatus = "completed"
	// HandoffFailed is a handoff that ended without moving the session, with its error kept
	HandoffFailed HandoffStatus = "failed"
)

// HandoffStatuses returns every handoff state, in the order a handoff passes through them.
func HandoffStatuses() []HandoffStatus {
	return []HandoffStatus{HandoffPending, HandoffRunning, HandoffCompleted, HandoffFailed}
}

// Valid reports whether s is one of HandoffStatuses.
func (s HandoffStatus) Valid() bool { return slices.Contains(HandoffStatuses(), s) }

// Check returns nil when s is valid, and an invalid_params refusal for field otherwise.
func (s HandoffStatus) Check(field string) error {
	if s.Valid() {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, field, "the value is not a handoff state")
}

// Requestable reports whether a session whose handoff is in state s may request a new handoff: no handoff state, a completed one or a
// failed one. A handoff that waits or runs is in flight.
func (s HandoffStatus) Requestable() bool {
	return s == "" || s == HandoffCompleted || s == HandoffFailed
}

// HandoffState is the stored handoff of a session: its state, the chat app it moves to and the last error. Platform and Error are empty
// when the session stores none.
type HandoffState struct {
	State    HandoffStatus
	Platform string
	Error    string
}

// PendingHandoff is a session that waits for a handoff, with what the dispatcher of the chat app reads: the chat app, the title and the
// start time, which orders the list. Platform and Title are empty when the session stores none.
type PendingHandoff struct {
	Session  string
	Platform string
	Title    string
	Started  time.Time
}

// HandoffReclaim is what ReclaimHandoffs settled: the sessions whose handoff waits again, and the sessions whose handoff failed.
type HandoffReclaim struct {
	Requeued []string
	Failed   []string
}

// HandoffErrorMax caps the characters that a failed handoff keeps from its error.
const HandoffErrorMax = 500

// HandoffError returns failure the way a failed handoff stores it: valid UTF-8, the way StoredText makes it, and at most HandoffErrorMax
// characters.
func HandoffError(failure string) string { return coordChars(StoredText(failure), HandoffErrorMax) }

// DelegationState is the stored state of a background unit in the delegation ledger: running while it runs, and the state its end
// recorded afterwards. Running is the one state in flight: a row in any other state is finished for every read and sweep.
type DelegationState string

const (
	// DelegationRunning is a unit that still runs
	DelegationRunning DelegationState = "running"
	// DelegationStalling is a unit that went quiet and is being given its grace before it counts as stalled
	DelegationStalling DelegationState = "stalling"
	// DelegationCompleted is a unit whose every task finished
	DelegationCompleted DelegationState = "completed"
	// DelegationError is a unit that ended on an error
	DelegationError DelegationState = "error"
	// DelegationFailed is a unit that failed, such as the failed completion that a give-up of a promised resume records
	DelegationFailed DelegationState = "failed"
	// DelegationFailure is a unit whose run failed before it could report
	DelegationFailure DelegationState = "failure"
	// DelegationTimeout is a unit that ran past its time limit
	DelegationTimeout DelegationState = "timeout"
	// DelegationInterrupted is a unit that a person or the parent stopped
	DelegationInterrupted DelegationState = "interrupted"
	// DelegationStalled is a unit that stayed quiet past its grace
	DelegationStalled DelegationState = "stalled"
	// DelegationUnknown is a unit whose process stopped while it ran, so its outcome is not known
	DelegationUnknown DelegationState = "unknown"
)

// DelegationStates returns every ledger state, in the order the schema lists them.
func DelegationStates() []DelegationState {
	return []DelegationState{DelegationRunning, DelegationStalling, DelegationCompleted, DelegationError, DelegationFailed,
		DelegationFailure, DelegationTimeout, DelegationInterrupted, DelegationStalled, DelegationUnknown}
}

// CompletionStates returns the states a worker's completion of a unit may carry: completed, error, interrupted, stalled and unknown.
func CompletionStates() []DelegationState {
	return []DelegationState{DelegationCompleted, DelegationError, DelegationInterrupted, DelegationStalled, DelegationUnknown}
}

// Valid reports whether s is one of DelegationStates.
func (s DelegationState) Valid() bool { return slices.Contains(DelegationStates(), s) }

// Check returns nil when s is valid, and an invalid_params refusal for field otherwise.
func (s DelegationState) Check(field string) error {
	if s.Valid() {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, field, "the value is not a delegation state")
}

// Finished reports whether a unit in state s ended: every state but running.
func (s DelegationState) Finished() bool { return s != DelegationRunning }

// Completion reports whether s is one of CompletionStates.
func (s DelegationState) Completion() bool { return slices.Contains(CompletionStates(), s) }

// DeliveryState is the delivery of the result of a finished unit to its parent: pending admits claims, and delivered and dropped end
// them.
type DeliveryState string

const (
	// DeliveryPending is a result that waits to be delivered
	DeliveryPending DeliveryState = "pending"
	// DeliveryDelivered is a result that reached its parent, or that is recorded and never offered
	DeliveryDelivered DeliveryState = "delivered"
	// DeliveryDropped is a result whose delivery ended without reaching the parent: its attempts ran out or it grew too old
	DeliveryDropped DeliveryState = "dropped"
)

// DeliveryStates returns every delivery state, in the order the schema lists them.
func DeliveryStates() []DeliveryState {
	return []DeliveryState{DeliveryPending, DeliveryDelivered, DeliveryDropped}
}

// CompletionDeliveries returns the deliveries a completion may be recorded with: pending, which is offered to the parent, and delivered,
// which never is.
func CompletionDeliveries() []DeliveryState {
	return []DeliveryState{DeliveryPending, DeliveryDelivered}
}

// Valid reports whether d is one of DeliveryStates.
func (d DeliveryState) Valid() bool { return slices.Contains(DeliveryStates(), d) }

// Check returns nil when d is valid, and an invalid_params refusal for field otherwise.
func (d DeliveryState) Check(field string) error {
	if d.Valid() {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, field, "the value is not a delivery state")
}

// completion returns the delivery a completion or a recovery records: d, or DeliveryPending when d is empty, and an invalid_params
// refusal for field delivery when that is not one of CompletionDeliveries
func (d DeliveryState) completion() (DeliveryState, error) {
	d = cmp.Or(d, DeliveryPending)
	if !slices.Contains(CompletionDeliveries(), d) {
		return "", fault.Refuse(fault.ReasonInvalidParams, "delivery", "a completion is recorded as pending or delivered")
	}
	return d, nil
}

// The limits of the delegation ledger
const (
	// DelegationMaxDeliveries is how many delivery claims a completion may spend before its delivery becomes dropped
	DelegationMaxDeliveries = 8
	// DelegationClaimStale is how long a delivery claim blocks other claimants: an older claim is taken over
	DelegationClaimStale = 5 * time.Minute
	// DelegationReplayMaxAge is the age past which a pending completion is dropped and not offered again, counted from its completion
	// time, or from its dispatch time when it has none. The result stays readable
	DelegationReplayMaxAge = 48 * time.Hour
	// DelegationOrphanStale is how long a finished row with a pending delivery stays untouched before the orphan sweep considers it
	DelegationOrphanStale = time.Minute
	// DelegationRetention is how long a delivered row stays after its last update before the prune deletes it
	DelegationRetention = 7 * 24 * time.Hour
	// DelegationMaxTerminal caps the finished rows the prune keeps for each profile, deleting delivered ones first
	DelegationMaxTerminal = 50
	// DelegationMaxPending caps the finished rows with a pending delivery the prune keeps for each profile
	DelegationMaxPending = 1000
	// DelegationFailureWindow is how far back FinishedDelegations reads
	DelegationFailureWindow = 24 * time.Hour
	// DelegationFinishedLimit is the most rows FinishedDelegations returns when its query sets no limit
	DelegationFinishedLimit = 20
	// LedgerPatience is how long a delegation ledger or delivery obligation verb waits for the store before it gives up with an error of
	// kind fault.ErrContention
	LedgerPatience = 10 * time.Second
)

// DelegationTaskKeys returns the keys the task of a dispatch may carry.
func DelegationTaskKeys() []string {
	return []string{"goal", "goals", "context", "toolsets", "role", "model", "is_batch", "task_indexes"}
}

// DelegationRouteKeys maps each route key of a completion event to the ledger column that keeps it: the chat key is origin_session,
// and the parent, window and origin session ids keep their names.
func DelegationRouteKeys() map[string]string {
	return map[string]string{
		"session_key":          "origin_session",
		"parent_session_id":    "parent_session_id",
		"origin_ui_session_id": "origin_ui_session_id",
		"origin_session_id":    "origin_session_id",
	}
}

// DelegationEventKeys returns the keys a completion event of a worker may carry: the task keys, the route keys, and the keys of the
// event itself.
func DelegationEventKeys() []string {
	return slices.Concat(DelegationTaskKeys(),
		[]string{"session_key", "parent_session_id", "origin_ui_session_id", "origin_session_id"},
		[]string{"type", "delegation_id", "status", "completed_at", "dispatched_at", "summary", "error", "api_calls", "duration_seconds",
			"total_duration_seconds", "results", "live_transcripts", "group", "exit_reason", "stalled_after_quiet_seconds",
			"stall_threshold_seconds", "stall_phase", "stall_grace_seconds"})
}

// Delegation is one row of the delegation ledger. Task, Event and Result are the decoded JSON values, nil when the row stores none, and
// the caller redacts Result before it shows it. Record keeps the facts icebath adds about the unit beyond the delivery protocol, an
// empty object when none were stored. A time the row leaves NULL is the zero time, and a text it leaves NULL is empty.
type Delegation struct {
	ID      string
	Profile string
	// SessionKey is the chat key the unit came from (origin_session), UISession the window session it came from, Parent the parent
	// session, and OriginSession the id of the session it came from
	SessionKey    string
	UISession     string
	Parent        string
	OriginSession string
	State         DelegationState
	Dispatched    time.Time
	// Completed is zero while the unit runs
	Completed time.Time
	// Updated moves with every write to the row, and the compares of RecoverDelegations, ReviseDelegation and ForgetDelegation read it
	Updated  time.Time
	Task     any
	Event    any
	Result   any
	Record   *jsonx.Object
	Delivery DeliveryState
	Attempts int
	// Delivered is the time the delivery was marked delivered
	Delivered time.Time
	// Owner is the process key of the process that runs the unit, and Execution the id of the worker execution that dispatched it
	Owner     string
	Execution string
	// Claim is the delivery claim that holds the completion now, and Claimed the time it was taken
	Claim   string
	Claimed time.Time
}

// Check returns nil when d is a ledger row the contract accepts, and an invalid_params refusal otherwise: an empty id for field
// delegation_id, attempts below zero for field delivery_attempts, and a delivery outside DeliveryStates for field delivery_state.
func (d *Delegation) Check() error {
	switch {
	case d.ID == "":
		return fault.Refuse(fault.ReasonInvalidParams, "delegation_id", "the value is empty")
	case d.Attempts < 0:
		return fault.Refuse(fault.ReasonInvalidParams, "delivery_attempts", "a count of delivery attempts is never below zero")
	}
	return d.Delivery.Check("delivery_state")
}

// DelegationDispatch is the start of a background unit as DispatchDelegation records it. A zero Dispatched is the clock of the store,
// and a nil Record stores an empty object. Owner is the process key of the process that runs the unit.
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

// Check returns nil when the id of d is an identity text, and the invalid_params refusal of Identity for field delegation_id otherwise.
func (d DelegationDispatch) Check() error { return Identity("delegation_id", d.ID) }

// DelegationCompletion is the end of a background unit as CompleteDelegation records it. A zero Completed is the clock of the store, and
// an empty Delivery is DeliveryPending.
type DelegationCompletion struct {
	ID        string
	State     DelegationState
	Completed time.Time
	Event     any
	Result    any
	Delivery  DeliveryState
}

// Check returns nil when c is a completion CompleteDelegation records, and an invalid_params refusal otherwise: an id that Identity
// refuses (field delegation_id), a state outside DelegationStates (field state) and a delivery other than pending or delivered (field
// delivery).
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

// Deliver returns the delivery the completion records: Delivery, or DeliveryPending when Delivery is empty.
func (c DelegationCompletion) Deliver() DeliveryState { return cmp.Or(c.Delivery, DeliveryPending) }

// DelegationRecovery is the boot recovery of one unit whose process stopped while it ran, built outside the store from the row the caller
// read. The store writes it only while the row still has ExpectedState and ExpectedUpdated, the state and the Updated time of that read:
// the row becomes unknown with Completed, Event, Result and Delivery. A zero Completed is the clock of the store, and an empty Delivery is
// DeliveryPending. A delivered recovery is recorded and never offered, because every child of the unit waits on a promised automatic
// resume.
type DelegationRecovery struct {
	ID              string
	ExpectedState   DelegationState
	ExpectedUpdated time.Time
	Completed       time.Time
	Event           any
	Result          any
	Delivery        DeliveryState
}

// Check returns nil when r is a recovery RecoverDelegations writes, and an invalid_params refusal otherwise: an id that Identity refuses
// (field delegation_id) and a delivery other than pending or delivered (field delivery).
func (r DelegationRecovery) Check() error {
	if err := Identity("delegation_id", r.ID); err != nil {
		return err
	}
	_, err := r.Delivery.completion()
	return err
}

// Deliver returns the delivery the recovery records: Delivery, or DeliveryPending when Delivery is empty.
func (r DelegationRecovery) Deliver() DeliveryState { return cmp.Or(r.Delivery, DeliveryPending) }

// PendingCompletion is a completion to offer to its parent: the stored event, decoded, with the completion and dispatch times of its row.
// Completed is zero when the row has no completion time.
type PendingCompletion struct {
	ID         string
	Event      any
	Completed  time.Time
	Dispatched time.Time
}

// OrphanCompletion is an orphan candidate as the caller judges it: the id of the row, its owner, empty for a row that no process owns,
// and its updated time.
type OrphanCompletion struct {
	ID      string
	Owner   string
	Updated time.Time
}

// OrphanSweep is what the caller decided about the orphan candidates before SweepOrphans or OrphanOffers. Dead lists the owners whose
// processes are gone, with an empty string for the rows that no process owns, which the caller judged with the running registry. Exclude
// lists the units the caller still offers itself, and Lost lists the units whose offer the caller lost from memory, which the sweep
// takes up whoever owns them. A zero Now is the clock of the store.
type OrphanSweep struct {
	Now     time.Time
	Exclude []string
	Dead    []string
	Lost    []string
}

// Selected reports whether the sweep takes up the candidate with the id and owner: a lost unit always, and otherwise a unit outside
// Exclude whose owner is in Dead.
func (s OrphanSweep) Selected(id, owner string) bool {
	return slices.Contains(s.Lost, id) || !slices.Contains(s.Exclude, id) && slices.Contains(s.Dead, owner)
}

// FinishedQuery selects the finished rows that FinishedDelegations reads. A row matches when UISession equals its window session or
// Parent equals its parent session, a selector that is empty matching nothing. Limit is the most rows it returns, DelegationFinishedLimit
// when it is zero or below, and a zero Now is the clock of the store.
type FinishedQuery struct {
	UISession string
	Parent    string
	Limit     int
	Now       time.Time
}

// Most returns the most rows the query returns: Limit, or DelegationFinishedLimit when Limit is zero or below.
func (q FinishedQuery) Most() int {
	if q.Limit <= 0 {
		return DelegationFinishedLimit
	}
	return q.Limit
}

// coordChars returns text cut to its first limit characters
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
