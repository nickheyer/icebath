package authority

import (
	"context"
	"math"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Subagent records persist delegated child state across crashes and restarts so parents or the scheduler can resume them.
// Each row pairs typed columns with a caller-owned JSON Document modified only via Subagents methods, and a promised record without a
// give-up still expects a report.

// AutoResumeMax caps automatic resume attempts per subagent record.
const AutoResumeMax = 2

// ExpiredRetention is how long expired, unowed records remain after their last update before pruning.
const ExpiredRetention = 7 * 24 * time.Hour

// StopShutdown marks running subagent records during process shutdown so restarts treat them as resumable rather than user-stopped.
const StopShutdown = "shutdown"

// AutoResumeCancelled prefixes cancellation messages when a parent cancels automatic resumption.
const AutoResumeCancelled = "Not continued: its parent cancelled the automatic resume"

// Cancellation notes recorded when a parent session stops wanting a child resumed.
const (
	// ParentGone indicates the parent session no longer exists in the profile.
	ParentGone = "its parent session no longer exists"
	// ParentStopped indicates the parent stopped the child without a custom note.
	ParentStopped = "its parent stopped it"
)

// Reserved keys within a subagent run Document managed by Subagents methods.
const (
	// AutoPromisedKey is true when the stop promised an automatic resume to the parent.
	AutoPromisedKey = "auto_promised"
	// AutoGaveUpKey stores the give-up reason once the final failure report has been recorded.
	AutoGaveUpKey = "auto_gave_up"
	// AutoOffKey stores the reason automatic resumes were permanently disabled.
	AutoOffKey = "auto_off"
	// AutoNoteKey stores why automatic resumption is blocked or ended.
	AutoNoteKey = "auto_note"
	// AutoAttemptsKey counts automatic resume attempts (incremented before starting each run).
	AutoAttemptsKey = "auto_attempts"
	// AutoLastAtKey records the Unix timestamp (seconds) of the latest automatic claim.
	AutoLastAtKey = "auto_last_at"
	// AutoClaimKey stores the claiming parent session ID while an automatic continue is starting.
	AutoClaimKey = "auto_claim"
	// AutoCancelKey stores {"state", "note"} for cancellations arriving during a manual continue claim.
	AutoCancelKey = "auto_cancel"
	// UnitKey stores the reporting background unit's delegation ID.
	UnitKey = "unit_id"
	// DelegationKey stores the initiating delegation ID (fallback when UnitKey is unset or null).
	DelegationKey = "delegation_id"
	// CwdKey stores the run's latest working directory.
	CwdKey = "cwd"
	// BaselinesKey maps main repository worktree paths to baseline worktree sets captured on entry.
	BaselinesKey = "repo_baselines"
)

// SubagentState represents the lifecycle state column for a subagent record.
type SubagentState string

const (
	// SubagentRunning indicates an active run.
	SubagentRunning SubagentState = "running"
	// SubagentClaimed indicates a record claimed for continuation startup.
	SubagentClaimed SubagentState = "claimed"
	// SubagentResumable indicates a stopped run eligible for continuation with its worktree pinned.
	SubagentResumable SubagentState = "resumable"
	// SubagentCompleted indicates a finished run.
	SubagentCompleted SubagentState = "completed"
	// SubagentStopped indicates a run stopped by a user or parent session.
	SubagentStopped SubagentState = "stopped"
	// SubagentSuperseded indicates a run with a superseded parent, requiring manual continuation.
	SubagentSuperseded SubagentState = "superseded"
	// SubagentExpired indicates a finished record with an elapsed TTL.
	SubagentExpired SubagentState = "expired"
)

// SubagentStates returns all subagent states in schema order.
func SubagentStates() []SubagentState {
	return []SubagentState{SubagentRunning, SubagentClaimed, SubagentResumable, SubagentCompleted, SubagentStopped, SubagentSuperseded,
		SubagentExpired}
}

// Valid reports whether s is in SubagentStates.
func (s SubagentState) Valid() bool { return slices.Contains(SubagentStates(), s) }

// Check returns nil if s is valid, or an invalid_params refusal for field.
func (s SubagentState) Check(field string) error {
	if s.Valid() {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, field, "invalid subagent state")
}

// Inflight reports whether s is running or claimed.
func (s SubagentState) Inflight() bool { return s == SubagentRunning || s == SubagentClaimed }

// Finished reports whether s is resumable, completed, stopped, or superseded (eligible for continuation or TTL expiration).
func (s SubagentState) Finished() bool {
	return s == SubagentResumable || s == SubagentCompleted || s == SubagentStopped || s == SubagentSuperseded
}

// Cancels reports whether transitioning to s clears a promised report obligation (stopped or superseded).
func (s SubagentState) Cancels() bool { return s == SubagentStopped || s == SubagentSuperseded }

// Subagent represents a persisted subagent run record.
type Subagent struct {
	ID        string
	Profile   string
	State     SubagentState
	Pinned    bool
	StopCause string // Empty if unset.
	Owner     string // Process key of active runner/claimer, or empty.
	Document  *jsonx.Object
	Created   time.Time
	Updated   time.Time
	Expires   time.Time // Zero if non-expiring.
}

// Owed reports whether s promised an automatic resume without a recorded give-up.
func (s *Subagent) Owed() bool {
	return subagentTruthy(s.field(AutoPromisedKey)) && jsonx.KindOf(s.field(AutoGaveUpKey)) == jsonx.KindNone
}

// Attempts returns the automatic resume attempt count (clamped to int bounds), or invalid_params if non-integer.
func (s *Subagent) Attempts() (int, error) {
	value := s.field(AutoAttemptsKey)
	if !subagentTruthy(value) {
		return 0, nil
	}
	n, err := jsonx.PyInt(value)
	if err != nil {
		return 0, fault.Refuse(fault.ReasonInvalidParams, AutoAttemptsKey, "auto_attempts must be an integer")
	}
	switch {
	case n.IsInt64() && n.Int64() >= math.MinInt && n.Int64() <= math.MaxInt:
		return int(n.Int64()), nil
	case n.Sign() > 0:
		return math.MaxInt, nil
	}
	return math.MinInt, nil
}

// Note returns auto_note formatted as text, or "" if absent or falsy.
func (s *Subagent) Note() string {
	if value := s.field(AutoNoteKey); subagentTruthy(value) {
		return subagentText(value)
	}
	return ""
}

// Claim returns auto_claim formatted as text, or "" if absent or falsy.
func (s *Subagent) Claim() string {
	if value := s.field(AutoClaimKey); subagentTruthy(value) {
		return subagentText(value)
	}
	return ""
}

// UnstartedAutoClaim reports whether s is claimed with a truthy auto_claim before run startup.
func (s *Subagent) UnstartedAutoClaim() bool {
	return s != nil && s.State == SubagentClaimed && subagentTruthy(s.field(AutoClaimKey))
}

// Unit returns UnitKey (or DelegationKey if UnitKey is unset/null) as a string, or "" if absent or non-string.
func (s *Subagent) Unit() string {
	value := s.field(UnitKey)
	if jsonx.KindOf(value) == jsonx.KindNone {
		value = s.field(DelegationKey)
	}
	text, _ := value.(string)
	return text
}

// Expired reports whether s has a non-zero Expires timestamp at or before now.
func (s *Subagent) Expired(now time.Time) bool {
	return s != nil && !s.Expires.IsZero() && !s.Expires.After(now)
}

// Equal compares two Subagent records (including nil checks and JSON value equality on Document) for compare-and-swap.
func (s *Subagent) Equal(other *Subagent) bool {
	if s == nil || other == nil {
		return s == other
	}
	return s.ID == other.ID && s.Profile == other.Profile && s.State == other.State && s.Pinned == other.Pinned &&
		s.StopCause == other.StopCause && s.Owner == other.Owner && s.Created.Equal(other.Created) && s.Updated.Equal(other.Updated) &&
		s.Expires.Equal(other.Expires) && jsonx.Equal(subagentDocument(s.Document), subagentDocument(other.Document))
}

// field returns the Document value for key, or nil if s or Document is nil.
func (s *Subagent) field(key string) any {
	if s == nil {
		return nil
	}
	return s.Document.Value(key)
}

// SubagentWrite stores the column values and Document written when creating, stopping, or recovering a subagent record.
type SubagentWrite struct {
	State     SubagentState
	Pinned    bool
	StopCause string
	Owner     string
	Document  *jsonx.Object
	Expires   time.Time // Zero if non-expiring.
}

// Record returns a copy of Document stripped of store-managed columns and claim markers (state, stop_cause, auto_claim, auto_cancel).
func (w SubagentWrite) Record() *jsonx.Object {
	record := w.Document.Clone()
	for _, key := range []string{"state", "stop_cause", AutoClaimKey, AutoCancelKey} {
		record.Delete(key)
	}
	return record
}

// SubagentLimits configures resumable TTL and maximum pinned record retention per profile.
type SubagentLimits struct {
	TTL time.Duration
	Max int
}

// Cap returns Max clamped at 0.
func (l SubagentLimits) Cap() int { return max(l.Max, 0) }

// Horizon returns ExpiredRetention plus non-negative TTL.
func (l SubagentLimits) Horizon() time.Duration { return ExpiredRetention + max(l.TTL, 0) }

// SubagentRecovery specifies a boot recovery write guarded by expected inflight Owner.
type SubagentRecovery struct {
	ID    string
	Owner string
	Write SubagentWrite
}

// SubagentNote configures a state/note update applied by NoteSubagent.
type SubagentNote struct {
	// Note is stored at auto_note.
	Note string
	// State transitions matching rows when non-empty (stopped or superseded also clear pending report debt).
	State SubagentState
	// Unpin clears the pin flag when State transitions the row.
	Unpin bool
	// From restricts matching rows to these states.
	From []SubagentState
	// UnstartedClaim also matches claimed rows with an unstarted automatic claim.
	UnstartedClaim bool
}

// AutoResumeClaim is returned by ClaimAutoResume with the claimed record or the parent supersede note.
type AutoResumeClaim struct {
	Record     *Subagent
	Superseded string
}

// AutoStart is returned by StartAutoResumedRun indicating whether the run started or was cancelled.
type AutoStart struct {
	Written   bool
	Cancelled string
}

// AutoRefusal classifies why an automatic continuation failed before starting.
type AutoRefusal string

const (
	// AutoRefusalCancelled indicates a parent decision already updated the row, so only the attempt count is refunded.
	AutoRefusalCancelled AutoRefusal = "cancelled"
	// AutoRefusalTransient refunds the attempt and records auto_note for retry on a future tick.
	AutoRefusalTransient AutoRefusal = "transient"
	// AutoRefusalPermanent disables automatic resumption permanently via auto_off and auto_note.
	AutoRefusalPermanent AutoRefusal = "permanent"
)

// Check validates k as cancelled, transient, or permanent.
func (k AutoRefusal) Check(field string) error {
	switch k {
	case AutoRefusalCancelled, AutoRefusalTransient, AutoRefusalPermanent:
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, field, "invalid auto-resume refusal kind")
}

// GiveUp is the outcome returned by GiveUpAutoResume.
type GiveUp string

const (
	// GiveUpNotOwed indicates a cancellation cleared the debt before give-up ran.
	GiveUpNotOwed GiveUp = "not_owed"
	// GiveUpNoRoute indicates the subagent was marked, with no delegation unit row to report through.
	GiveUpNoRoute GiveUp = "no_route"
	// GiveUpRouteMoved indicates the delegation unit row changed concurrently, so nothing was written.
	GiveUpRouteMoved GiveUp = "route_moved"
	// GiveUpRecorded indicates the subagent was marked and a failed completion was queued for delivery.
	GiveUpRecorded GiveUp = "recorded"
)

// Dismissal is the outcome returned by DismissSubagent (empty if unchanged or concurrent modification).
type Dismissal string

const (
	// Dismissed indicates the waiting row was stopped/unpinned or its expired debt was cleared.
	Dismissed Dismissal = "dismissed"
	// DismissRecorded indicates a manual continue claim recorded the cancellation to apply on hand-back.
	DismissRecorded Dismissal = "recorded"
)

// DelegationRoute summarizes the parent delegation ledger row read when constructing a give-up completion.
type DelegationRoute struct {
	ID string
	// SessionKey is origin_session; UISession, Parent, and OriginSession identify originating sessions.
	SessionKey    string
	UISession     string
	Parent        string
	OriginSession string
	// Task and Result store decoded JSON values, or nil if absent.
	Task       any
	Result     any
	Dispatched time.Time
	Updated    time.Time
}

// GaveUpCompletion describes a failed delegation completion inserted when GiveUpAutoResume abandons a promised child.
type GaveUpCompletion struct {
	Unit        string
	UnitUpdated time.Time
	Event       *jsonx.Object
	Result      *jsonx.Object
	Owner       string
}

// ID returns delegation_id from Event as text, or "" if absent or non-string.
func (c *GaveUpCompletion) ID() string {
	if c == nil {
		return ""
	}
	return subagentText(c.Event.Value(DelegationKey))
}

// Task extracts goal, goals, context, toolsets, role, model, and is_batch from Event (defaulting missing keys to nil).
func (c *GaveUpCompletion) Task() *jsonx.Object {
	task := jsonx.NewObject()
	for _, key := range []string{"goal", "goals", "context", "toolsets", "role", "model", "is_batch"} {
		var value any
		if c != nil {
			value = c.Event.Value(key)
		}
		task.Set(key, value)
	}
	return task
}

// SupersedeScope selects delegation units matching any non-empty SessionKey, UISession, or Parent filter.
type SupersedeScope struct {
	SessionKey string
	UISession  string
	Parent     string
}

// ParentSupersededNote returns the supersede reason for a parent tip session (ParentGone if missing, "" if open, or ended reason).
func ParentSupersededNote(reason string, exists bool) string {
	switch {
	case !exists:
		return ParentGone
	case reason == "":
		return ""
	}
	return "its parent session ended (" + reason + ")"
}

// AutoResumeCancel formats AutoResumeCancelled with note.
func AutoResumeCancel(note string) string { return AutoResumeCancelled + ": " + note }

// RecordMoved formats a note indicating an expected record changed to state (or vanished when state is empty).
func RecordMoved(state SubagentState) string {
	if state == "" {
		return "the record moved (gone)"
	}
	return "the record moved (" + string(state) + ")"
}

// Subagents manages profile-scoped subagent records for continuation, worktree pinning, and automatic resume.
// Except for MarkShutdown, operations are scoped to one profile, validate IDs via Identity, and use compare-and-swap where expected is given.
type Subagents interface {
	// Subagent returns the record for id in profile, or nil if absent.
	Subagent(ctx context.Context, profile, id string) (*Subagent, error)
	// InflightSubagents returns all running or claimed records in profile ordered oldest updated first.
	InflightSubagents(ctx context.Context, profile string) ([]*Subagent, error)
	// ContinuableSubagents returns resumable subagent IDs associated with unit ordered oldest created first.
	ContinuableSubagents(ctx context.Context, profile, unit string) ([]string, error)
	// PinnedSubagents returns up to limit unexpired pinned records in resumable/superseded/running/claimed states, newest updated first.
	PinnedSubagents(ctx context.Context, profile string, limit int, now time.Time) ([]*Subagent, error)
	// AutoResumeCandidates returns resumable and unreported expired records ordered oldest updated first (or only unreported records when owedOnly is true).
	AutoResumeCandidates(ctx context.Context, profile string, owedOnly bool) ([]*Subagent, error)
	// HasOwedSubagents reports whether any resumable or expired record still expects a report (returning true on unreadable existing DBs).
	HasOwedSubagents(ctx context.Context, profile string) (bool, error)
	// WaitingSubagents returns unexpired unreported resumable records ordered oldest updated first.
	WaitingSubagents(ctx context.Context, profile string, now time.Time) ([]*Subagent, error)
	// ParentSuperseded returns ParentSupersededNote for the compression tip of parent within profile.
	ParentSuperseded(ctx context.Context, profile, parent string) (string, error)
	// DelegationRoute returns the delegation ledger row for id in profile, or nil if absent.
	DelegationRoute(ctx context.Context, profile, id string) (*DelegationRoute, error)

	// PutSubagent writes a subagent record via compare-and-swap against expected (nil requires non-existence) and optionally applies limits.
	PutSubagent(ctx context.Context, profile, id string, write SubagentWrite, expected *Subagent, limits *SubagentLimits,
		now time.Time) (bool, error)
	// StartAutoResumedRun atomically verifies parent liveness and unstarted auto-claim ownership, then applies PutSubagent against expected.
	StartAutoResumedRun(ctx context.Context, profile, id string, write SubagentWrite, expected *Subagent, owner string,
		now time.Time) (AutoStart, error)
	// CheckpointSubagent updates cwd and repo_baselines on a running subagent record and stamps Updated.
	CheckpointSubagent(ctx context.Context, profile, id, cwd string, baselines *jsonx.Object, now time.Time) (bool, error)
	// MarkShutdown sets StopCause=StopShutdown on all running records owned by owner across all profiles without moving Updated.
	MarkShutdown(ctx context.Context, owner string) (int, error)
	// ApplySubagentLimits expires elapsed records, deletes stale unowed expired records past Horizon, and unpins past Cap, returning id.
	ApplySubagentLimits(ctx context.Context, profile string, limits SubagentLimits, id string, now time.Time) (*Subagent, error)

	// ClaimSubagent transitions a record from from to SubagentClaimed owned by owner, clearing auto_promised.
	ClaimSubagent(ctx context.Context, profile, id string, from SubagentState, owner string, now time.Time) (bool, error)
	// HandBackSubagent returns an unstarted claimed record to state, applying any pending auto_cancel or updating auto_promised.
	HandBackSubagent(ctx context.Context, profile, id string, state SubagentState, promised *bool, owner string) error

	// NoteSubagent records note.Note on matching rows, clears auto_claim, stamps Updated, and optionally transitions State.
	NoteSubagent(ctx context.Context, profile, id string, note SubagentNote, now time.Time) (bool, error)
	// CancelExpiredSubagent records note and clears auto_promised on an unreported expired record.
	CancelExpiredSubagent(ctx context.Context, profile, id, note string, now time.Time) (bool, error)
	// CancelManualClaim records auto_cancel on a manually claimed record to apply when HandBackSubagent runs.
	CancelManualClaim(ctx context.Context, profile, id string, state SubagentState, note string, now time.Time) (bool, error)
	// ClaimAutoResume atomically checks eligibility and parent liveness, then claims the record for automatic continuation.
	ClaimAutoResume(ctx context.Context, profile, id string, attempts int, parent, owner string, now time.Time) (AutoResumeClaim, error)
	// ConfirmAutoStart verifies right before dispatch that an unstarted auto-claim and its parent are still active.
	ConfirmAutoStart(ctx context.Context, profile, id string) (string, error)
	// SettleAutoRefusal records cancellation, transient backoff, or permanent disabling after a pre-run continue refusal.
	SettleAutoRefusal(ctx context.Context, profile, id string, kind AutoRefusal, attempts int, note, owner string) error
	// GiveUpAutoResume marks an unreported record as given up and inserts completion if the unit row's Updated timestamp matches.
	GiveUpAutoResume(ctx context.Context, profile, id, reason string, completion *GaveUpCompletion, now time.Time) (GiveUp, error)
	// SupersedeSubagents marks matching claimed, resumable, and unreported expired records in scope as superseded or cancelled.
	SupersedeSubagents(ctx context.Context, profile, note string, scope SupersedeScope, promisedOnly bool) (int, error)
	// DismissSubagent cancels or stops a waiting subagent record if it still equals expected.
	DismissSubagent(ctx context.Context, profile string, expected *Subagent, note string, now time.Time) (Dismissal, error)
}

// subagentTruthy evaluates Python truthiness on decoded JSON values (false for None, false, 0, "", [], and {}).
func subagentTruthy(v any) bool {
	switch jsonx.KindOf(v) {
	case jsonx.KindNone:
		return false
	case jsonx.KindBool, jsonx.KindInt, jsonx.KindFloat:
		return !jsonx.Equal(v, 0)
	case jsonx.KindStr:
		return !jsonx.Equal(v, "")
	case jsonx.KindList:
		return !jsonx.Equal(v, []any{})
	case jsonx.KindDict:
		return !jsonx.Equal(v, map[string]any{})
	}
	return true
}

// subagentText formats v using Python str() semantics ("" for None).
func subagentText(v any) string {
	if jsonx.KindOf(v) == jsonx.KindNone {
		return ""
	}
	if text, err := jsonx.PyStr(v); err == nil {
		return text
	}
	return jsonx.Text(v)
}

// subagentDocument returns doc, or an empty *jsonx.Object if nil.
func subagentDocument(doc *jsonx.Object) *jsonx.Object {
	if doc == nil {
		return jsonx.NewObject()
	}
	return doc
}
