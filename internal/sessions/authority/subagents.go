package authority

import (
	"context"
	"math"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The subagent records below let a parent continue a delegated child after the child stopped or the process that ran it stopped or
// crashed, and let the scheduler resume such a child without a person while the parent still wants it. One row per subagent id keeps
// typed columns beside the run record, a JSON document the caller writes, and every change the store makes inside that document is a
// verb of Subagents. A record is owed when its stop promised the parent an automatic resume and no give-up was recorded since: the
// parent is then owed exactly one report.

// AutoResumeMax caps the automatic attempts that one record may spend.
const AutoResumeMax = 2

// ExpiredRetention is how long an expired record that is not owed a report stays after its last update, on top of the TTL, before the
// limits delete it.
const ExpiredRetention = 7 * 24 * time.Hour

// StopShutdown is the stop cause MarkShutdown writes on the running records for a process that is shutting down, so each record reads
// as stopped by a restart, which a later process resumes, and not as stopped by a person.
const StopShutdown = "shutdown"

// AutoResumeCancelled is the refusal text for an automatic start that the parent cancelled. AutoResumeCancel adds the reason to it.
const AutoResumeCancelled = "Not continued: its parent cancelled the automatic resume"

// The notes the store writes on a record and returns when a parent no longer wants its child resumed
const (
	// ParentGone is the note for a parent session that no longer exists in the profile
	ParentGone = "its parent session no longer exists"
	// ParentStopped is the note for an automatic start that finds the record stopped or superseded without a note of its own
	ParentStopped = "its parent stopped it"
)

// The keys in the run record that the verbs read and write. The verbs keep every other key as the caller wrote it
const (
	// AutoPromisedKey is true when the stop promised the parent an automatic resume
	AutoPromisedKey = "auto_promised"
	// AutoGaveUpKey holds the reason once the one give-up report for a promise was recorded
	AutoGaveUpKey = "auto_gave_up"
	// AutoOffKey holds the reason why automatic resumes of the record ended
	AutoOffKey = "auto_off"
	// AutoNoteKey holds why the scheduler does not run the record, or no longer runs it
	AutoNoteKey = "auto_note"
	// AutoAttemptsKey counts the automatic attempts spent, each counted before its run starts
	AutoAttemptsKey = "auto_attempts"
	// AutoLastAtKey holds the time of the last automatic claim, in seconds since the epoch
	AutoLastAtKey = "auto_last_at"
	// AutoClaimKey holds the parent session id while an automatic continue holds the record and no run started from it
	AutoClaimKey = "auto_claim"
	// AutoCancelKey holds an object with a state and a note: a cancel that arrived while the parent's own continue held the record,
	// which the hand-back of that claim applies
	AutoCancelKey = "auto_cancel"
	// UnitKey holds the delegation id of the background unit whose ledger row reports the run
	UnitKey = "unit_id"
	// DelegationKey holds the id of the delegation that started the run, which stands for the unit when UnitKey is unset or null
	DelegationKey = "delegation_id"
	// CwdKey holds the last working folder of the run
	CwdKey = "cwd"
	// BaselinesKey maps the main worktree of each repository the run entered to the worktrees that repository had when the run first
	// entered it
	BaselinesKey = "repo_baselines"
)

// SubagentState is the state column of a subagent record.
type SubagentState string

const (
	// SubagentRunning is a live run
	SubagentRunning SubagentState = "running"
	// SubagentClaimed is a record that a continue took over while the continued run starts
	SubagentClaimed SubagentState = "claimed"
	// SubagentResumable is a stopped run that can be continued, whose pin keeps its worktree while the pin lasts
	SubagentResumable SubagentState = "resumable"
	// SubagentCompleted is a run that finished its task
	SubagentCompleted SubagentState = "completed"
	// SubagentStopped is a run that a person or the parent stopped
	SubagentStopped SubagentState = "stopped"
	// SubagentSuperseded is a run whose parent moved on, so only a person continues it
	SubagentSuperseded SubagentState = "superseded"
	// SubagentExpired is a finished record whose TTL passed
	SubagentExpired SubagentState = "expired"
)

// SubagentStates returns every subagent state, in the order the schema lists them.
func SubagentStates() []SubagentState {
	return []SubagentState{SubagentRunning, SubagentClaimed, SubagentResumable, SubagentCompleted, SubagentStopped, SubagentSuperseded,
		SubagentExpired}
}

// Valid reports whether s is one of SubagentStates.
func (s SubagentState) Valid() bool { return slices.Contains(SubagentStates(), s) }

// Check returns nil when s is valid, and an invalid_params refusal for field otherwise.
func (s SubagentState) Check(field string) error {
	if s.Valid() {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, field, "the value is not a subagent state")
}

// Inflight reports whether s is running or claimed, the states that a live process holds.
func (s SubagentState) Inflight() bool { return s == SubagentRunning || s == SubagentClaimed }

// Finished reports whether the run of a record in s ended: resumable, completed, stopped or superseded. A continue rebuilds a child
// from a finished record, and the TTL expires only a finished record.
func (s SubagentState) Finished() bool {
	return s == SubagentResumable || s == SubagentCompleted || s == SubagentStopped || s == SubagentSuperseded
}

// Cancels reports whether a note that moves a record to s clears the debt of the record: stopped and superseded do.
func (s SubagentState) Cancels() bool { return s == SubagentStopped || s == SubagentSuperseded }

// Subagent is one stored subagent record. Document is the run record: it never carries state or stop_cause, and it carries auto_claim
// and auto_cancel only while a claim holds the row. A time column the row leaves NULL is the zero time.
type Subagent struct {
	ID        string
	Profile   string
	State     SubagentState
	Pinned    bool
	StopCause string // empty when the run has no stop cause
	Owner     string // the process key for the process that runs or claimed the record, empty when none does
	Document  *jsonx.Object
	Created   time.Time
	Updated   time.Time
	Expires   time.Time // zero when the record never expires
}

// Owed reports whether the parent is owed exactly one report for s: its stop promised an automatic resume, and no give-up was
// recorded since.
func (s *Subagent) Owed() bool {
	return subagentTruthy(s.field(AutoPromisedKey)) && jsonx.KindOf(s.field(AutoGaveUpKey)) == jsonx.KindNone
}

// Attempts returns the automatic attempts that s spent. An unset count, or one that reads as false, is zero, and a count past the int
// range reads as the nearest int. A count that is not a whole number Python's int() reads is an invalid_params refusal.
func (s *Subagent) Attempts() (int, error) {
	value := s.field(AutoAttemptsKey)
	if !subagentTruthy(value) {
		return 0, nil
	}
	n, err := jsonx.PyInt(value)
	if err != nil {
		return 0, fault.Refuse(fault.ReasonInvalidParams, AutoAttemptsKey, "the automatic attempt count is not a whole number")
	}
	switch {
	case n.IsInt64() && n.Int64() >= math.MinInt && n.Int64() <= math.MaxInt:
		return int(n.Int64()), nil
	case n.Sign() > 0:
		return math.MaxInt, nil
	}
	return math.MinInt, nil
}

// Note returns the note at auto_note as text, and an empty string when the record has none or the note reads as false.
func (s *Subagent) Note() string {
	if value := s.field(AutoNoteKey); subagentTruthy(value) {
		return subagentText(value)
	}
	return ""
}

// Claim returns the parent session id at auto_claim as text, and an empty string when no automatic continue holds s.
func (s *Subagent) Claim() string {
	if value := s.field(AutoClaimKey); subagentTruthy(value) {
		return subagentText(value)
	}
	return ""
}

// UnstartedAutoClaim reports whether an automatic continue holds s and no run started from it: s is claimed and has auto_claim set.
func (s *Subagent) UnstartedAutoClaim() bool {
	return s != nil && s.State == SubagentClaimed && subagentTruthy(s.field(AutoClaimKey))
}

// Unit returns the delegation id of the background unit that reports the run: unit_id, or delegation_id when unit_id is unset or
// null. A value that is not text names no unit and reads as an empty string.
func (s *Subagent) Unit() string {
	value := s.field(UnitKey)
	if jsonx.KindOf(value) == jsonx.KindNone {
		value = s.field(DelegationKey)
	}
	text, _ := value.(string)
	return text
}

// Expired reports whether the TTL of s passed by now: s has an expiry at or before now.
func (s *Subagent) Expired(now time.Time) bool {
	return s != nil && !s.Expires.IsZero() && !s.Expires.After(now)
}

// Equal reports whether s and other are the same row: every column equal, and the two documents equal the way Python compares decoded
// JSON. Two nil records are equal, which is how a compare-and-swap expects no row, and a nil document equals an empty one.
func (s *Subagent) Equal(other *Subagent) bool {
	if s == nil || other == nil {
		return s == other
	}
	return s.ID == other.ID && s.Profile == other.Profile && s.State == other.State && s.Pinned == other.Pinned &&
		s.StopCause == other.StopCause && s.Owner == other.Owner && s.Created.Equal(other.Created) && s.Updated.Equal(other.Updated) &&
		s.Expires.Equal(other.Expires) && jsonx.Equal(subagentDocument(s.Document), subagentDocument(other.Document))
}

// field returns the value at key in the document of s, and nil when s or its document has none
func (s *Subagent) field(key string) any {
	if s == nil {
		return nil
	}
	return s.Document.Value(key)
}

// SubagentWrite is a whole row as a run start, a run stop or a boot recovery writes it. The verb stores Record, stamps the updated time,
// and stamps the created time on an insert and keeps it on an update.
type SubagentWrite struct {
	State     SubagentState
	Pinned    bool
	StopCause string
	Owner     string
	Document  *jsonx.Object
	Expires   time.Time // zero when the record never expires
}

// Record returns the document a write stores: Document without state, stop_cause, auto_claim and auto_cancel, in the key order of
// Document. A nil Document gives an empty object.
func (w SubagentWrite) Record() *jsonx.Object {
	record := w.Document.Clone()
	for _, key := range []string{"state", "stop_cause", AutoClaimKey, AutoCancelKey} {
		record.Delete(key)
	}
	return record
}

// SubagentLimits are the resumable settings of a profile as the caller read them: TTL is how long a stopped record stays resumable and
// pinned, and Max is how many pinned records the profile keeps, newest first.
type SubagentLimits struct {
	TTL time.Duration
	Max int
}

// Cap returns Max, and zero when Max is below zero.
func (l SubagentLimits) Cap() int { return max(l.Max, 0) }

// Horizon returns how long after its last update an expired record that is not owed a report stays before the limits delete it:
// ExpiredRetention plus the TTL, where a TTL below zero counts as zero.
func (l SubagentLimits) Horizon() time.Duration { return ExpiredRetention + max(l.TTL, 0) }

// SubagentRecovery is the boot recovery of one record whose owner process is gone, built outside the store from the record the caller
// read. The store writes Write only while the row is still running or claimed and still stamped with Owner, the process that is gone.
// An empty Owner stands for a row that no process holds, whose owner is gone as surely as a dead one.
type SubagentRecovery struct {
	ID    string
	Owner string
	Write SubagentWrite
}

// SubagentNote is what NoteSubagent records, and on which rows. A row qualifies when its state is in From, or, with UnstartedClaim,
// when an automatic continue holds it and no run started from it.
type SubagentNote struct {
	// Note is the reason, stored at auto_note
	Note string
	// State moves the row there when it is set. A move to stopped or superseded also clears the debt
	State SubagentState
	// Unpin drops the pin when State moves the row
	Unpin bool
	// From lists the states a row may be in. A note on a child that waits for its resume lists SubagentResumable alone
	From []SubagentState
	// UnstartedClaim also admits a claimed row that an automatic continue holds before its run starts
	UnstartedClaim bool
}

// AutoResumeClaim is the answer to an automatic claim: the claimed row, or the note for a parent that moved on with a nil Record, or
// neither when the row moved since the caller read it.
type AutoResumeClaim struct {
	Record     *Subagent
	Superseded string
}

// AutoStart is the answer to the start of an automatic run: Written when the run record landed, Cancelled with the reason the last word
// of the parent gives, or neither when the row moved since the caller read it.
type AutoStart struct {
	Written   bool
	Cancelled string
}

// AutoRefusal is how a continue that was refused before anything ran settles.
type AutoRefusal string

const (
	// AutoRefusalCancelled means a decision of the parent already wrote the row, so only the attempt goes back
	AutoRefusalCancelled AutoRefusal = "cancelled"
	// AutoRefusalTransient gives the attempt back and keeps the note, because a later tick can succeed
	AutoRefusalTransient AutoRefusal = "transient"
	// AutoRefusalPermanent ends the automatic resumes of the record
	AutoRefusalPermanent AutoRefusal = "permanent"
)

// Check returns nil when k is one of the three refusal kinds, and an invalid_params refusal for field otherwise.
func (k AutoRefusal) Check(field string) error {
	switch k {
	case AutoRefusalCancelled, AutoRefusalTransient, AutoRefusalPermanent:
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, field, "the value is not a kind of refused continue")
}

// GiveUp is the outcome of GiveUpAutoResume.
type GiveUp string

const (
	// GiveUpNotOwed means a cancel cleared the debt since the caller read the record, so nothing was written
	GiveUpNotOwed GiveUp = "not_owed"
	// GiveUpNoRoute means the record was marked, and no unit row exists to report on
	GiveUpNoRoute GiveUp = "no_route"
	// GiveUpRouteMoved means the unit row changed since the caller read it, so nothing was written
	GiveUpRouteMoved GiveUp = "route_moved"
	// GiveUpRecorded means the record was marked and its failed completion waits for delivery
	GiveUpRecorded GiveUp = "recorded"
)

// Dismissal is the outcome of DismissSubagent, and empty when nothing changed or the row moved since the caller read it.
type Dismissal string

const (
	// Dismissed means the row was noted stopped and unpinned, or the debt of an expired row was cancelled
	Dismissed Dismissal = "dismissed"
	// DismissRecorded means the own continue of the parent holds the row, so the stop waits on the row for the hand-back of that claim
	DismissRecorded Dismissal = "recorded"
)

// DelegationRoute is the ledger row that the background unit of a child reports on, as the scheduler reads it.
type DelegationRoute struct {
	ID string
	// SessionKey is the chat key the unit came from (origin_session), UISession the window session it came from, Parent the parent
	// session, empty when none, and OriginSession the id of the session it came from
	SessionKey    string
	UISession     string
	Parent        string
	OriginSession string
	// Task and Result are the decoded task and result, nil when the row has none
	Task       any
	Result     any
	Dispatched time.Time
	Updated    time.Time
}

// GaveUpCompletion is the one failed completion that a give-up records, built outside the store from the DelegationRoute of the unit.
// The store inserts it as a new ledger row, never in place of a row, and only while the unit row still has the updated time
// UnitUpdated. The caller redacts Event and Result. The row takes its route from Event: session_key, origin_ui_session_id,
// parent_session_id and origin_session_id, and dispatched_at and completed_at, which are the time of the give-up when unset. It is
// failed, waits for delivery with no attempts spent, and is stamped with Owner.
type GaveUpCompletion struct {
	Unit        string
	UnitUpdated time.Time
	Event       *jsonx.Object
	Result      *jsonx.Object
	Owner       string
}

// ID returns the id of the new ledger row, the delegation_id of Event as text, and an empty string when Event has none.
func (c *GaveUpCompletion) ID() string {
	if c == nil {
		return ""
	}
	return subagentText(c.Event.Value(DelegationKey))
}

// Task returns the task the new ledger row stores: goal, goals, context, toolsets, role, model and is_batch from Event, each null when
// Event has no such key.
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

// SupersedeScope selects the background units of a conversation that a person stopped, reset or closed. A unit matches when any set
// field equals its route column: SessionKey its chat key (origin_session), UISession its window session (origin_ui_session_id) and
// Parent its parent session. A scope with no field set selects nothing.
type SupersedeScope struct {
	SessionKey string
	UISession  string
	Parent     string
}

// ParentSupersededNote returns why a parent no longer wants its child resumed, from the live tip of the compression chain of the
// parent: ParentGone when the tip does not exist, "its parent session ended (<reason>)" when the tip ended, and an empty string while
// the tip is open. reason is the end reason of the tip, empty while the tip is open. icebath ends a session only for a reason that a
// person or a chat app policy chose, the End reasons of package sessions, while a process that stops or a window that closes leaves
// the session open, so every end reason supersedes.
func ParentSupersededNote(reason string, exists bool) string {
	switch {
	case !exists:
		return ParentGone
	case reason == "":
		return ""
	}
	return "its parent session ended (" + reason + ")"
}

// AutoResumeCancel returns the refusal text for an automatic start that note cancelled: AutoResumeCancelled, a colon and the note.
func AutoResumeCancel(note string) string { return AutoResumeCancelled + ": " + note }

// RecordMoved returns the note for an automatic start that found the record in state, which is not the claim it expected, and for one
// that found no record when state is empty.
func RecordMoved(state SubagentState) string {
	if state == "" {
		return "the record moved (gone)"
	}
	return "the record moved (" + string(state) + ")"
}

// Subagents keeps the subagent records of each profile. Every verb runs in one transaction or one read, and every verb but MarkShutdown
// sees only the rows of its profile, as if each profile had a store of its own, so a cap, an expiry and a list never reach another
// profile. A write that the caller computed from a record it read is a compare-and-swap: it applies only while the stored row still
// equals the expected record, and a lost write reports false so the caller reads again. A decision that depends on another table, such
// as whether the parent still wants the child, is made inside the transaction of the verb, so nothing the parent does lands between the
// answer and the write that acts on it. A verb for a profile that no longer exists creates nothing and writes nothing: a write answers
// what a write that changed nothing answers, and a read answers no row. Every verb checks its texts with Identity before it opens a
// transaction and refuses one that Identity refuses with invalid_params: the profile, the subagent id (field subagent_id), a unit or
// delegation id it looks up, and an owner, which is the process key of the caller, except where a verb gives an empty value a meaning.
// A state or refusal kind outside its vocabulary is an invalid_params refusal too. A now that is the zero time means the clock of the
// store.
type Subagents interface {
	// Subagent returns the record with the id, or nil when the profile has none.
	Subagent(ctx context.Context, profile, id string) (*Subagent, error)
	// InflightSubagents returns every running or claimed record, oldest updated first, for the boot recovery to judge each owner.
	InflightSubagents(ctx context.Context, profile string) ([]*Subagent, error)
	// ContinuableSubagents returns the ids of the resumable records that the background unit reports, the records whose Unit is unit,
	// oldest created first.
	ContinuableSubagents(ctx context.Context, profile, unit string) ([]string, error)
	// PinnedSubagents returns the records the worktree sweep keeps: pinned records in resumable, superseded, running or claimed that
	// have not expired by now, newest updated first, at most limit of them and none when limit is below one. It only reads, so a
	// database file that does not exist answers no records without being created, and a database it cannot read answers no records.
	// It returns an error only when ctx ends or the profile fails the identity check.
	PinnedSubagents(ctx context.Context, profile string, limit int, now time.Time) ([]*Subagent, error)
	// AutoResumeCandidates returns the records the scheduler acts on, oldest updated first: the resumable ones and the owed expired
	// ones, or with owedOnly only the owed ones of those.
	AutoResumeCandidates(ctx context.Context, profile string, owedOnly bool) ([]*Subagent, error)
	// HasOwedSubagents reports whether a resumable or expired record is owed its report. It only reads, so a database file that does
	// not exist answers false without being created, and a database it cannot read answers true, which leaves the decision to the
	// writing pass that follows. It returns an error only when ctx ends or the profile fails the identity check.
	HasOwedSubagents(ctx context.Context, profile string) (bool, error)
	// WaitingSubagents returns the owed resumable records that have not expired by now, oldest updated first: the children that wait
	// on a promised automatic resume.
	WaitingSubagents(ctx context.Context, profile string, now time.Time) ([]*Subagent, error)
	// ParentSuperseded returns ParentSupersededNote for the live tip of the compression chain of the parent session, the walk the turn
	// lease uses, capped and stopped by a cycle. A tip that is not a session of the profile does not exist, and neither does an empty
	// parent. It returns an empty string while the parent still wants its child.
	ParentSuperseded(ctx context.Context, profile, parent string) (string, error)
	// DelegationRoute returns the ledger row of the background unit with the id, or nil when the profile has none.
	DelegationRoute(ctx context.Context, profile, id string) (*DelegationRoute, error)

	// PutSubagent writes the whole row while the stored row equals expected, and a nil expected means no row yet. An update keeps the
	// created time. With limits, ApplySubagentLimits runs after the write in the same transaction, as a stopped run does. It returns
	// false and writes nothing when the row moved.
	PutSubagent(ctx context.Context, profile, id string, write SubagentWrite, expected *Subagent, limits *SubagentLimits,
		now time.Time) (bool, error)
	// StartAutoResumedRun writes the run record of a run that the scheduler started, in one transaction that first gives the parent
	// its last word. A row that owner holds through an unstarted automatic claim whose parent still wants it goes on to the
	// compare-and-swap of PutSubagent against expected, and answers Written, or neither field when the row moved. When the parent of
	// that claim moved on, the row is noted superseded as an unstarted claim, its attempt goes back, and the answer is Cancelled with
	// AutoResumeCancel of the supersede note. A stopped or superseded row has its attempt given back and answers AutoResumeCancel of
	// its Note, or of ParentStopped when it has none. Any other row, a claim of another owner or no row at all answers
	// AutoResumeCancel of RecordMoved for its state and writes nothing. Giving an attempt back stores auto_attempts minus one, an
	// unset count read as one, and never below zero. A profile that no longer exists answers neither field.
	StartAutoResumedRun(ctx context.Context, profile, id string, write SubagentWrite, expected *Subagent, owner string,
		now time.Time) (AutoStart, error)
	// CheckpointSubagent stores cwd and baselines at cwd and repo_baselines in the document of a running row and stamps the updated
	// time. It reports whether a row changed, and leaves a row in any other state alone.
	CheckpointSubagent(ctx context.Context, profile, id, cwd string, baselines *jsonx.Object, now time.Time) (bool, error)
	// MarkShutdown writes StopShutdown as the stop cause of every running row that owner holds, in every profile that still exists,
	// before the shutdown stops those runs. Nothing else moves, the updated time included. It returns how many rows it marked.
	MarkShutdown(ctx context.Context, owner string) (int, error)
	// ApplySubagentLimits applies the limits of the profile in one write: a resumable, completed, stopped or superseded row whose
	// expiry is at or before now becomes expired and unpinned; an expired row that is not owed and was last updated more than the
	// Horizon of limits before now is deleted; and every pinned row past the newest Cap of limits by updated time loses its pin while
	// the row stays. It returns the row with the id as it is after that, or nil when id is empty or the row is gone.
	ApplySubagentLimits(ctx context.Context, profile string, limits SubagentLimits, id string, now time.Time) (*Subagent, error)

	// ClaimSubagent is the own continue of the parent: while the row is in from it becomes claimed by owner, its updated time is
	// stamped and its debt is cleared, which stores auto_promised false. It reports whether this call moved the row.
	ClaimSubagent(ctx context.Context, profile, id string, from SubagentState, owner string, now time.Time) (bool, error)
	// HandBackSubagent returns a claimed row that no run started from to state and removes auto_claim and auto_cancel. With a
	// non-empty owner only a row that owner holds moves, and every other row is left alone. A cancel recorded during the claim wins:
	// no debt stays, and a hand-back to resumable takes the state and the note of the cancel instead, unpinned when that state is
	// stopped. Otherwise promised, when it is not nil, is stored as auto_promised. The updated time does not move.
	HandBackSubagent(ctx context.Context, profile, id string, state SubagentState, promised *bool, owner string) error

	// NoteSubagent stores note.Note at auto_note, removes auto_claim and stamps the updated time on a row that note admits, and moves
	// it to note.State when that is set. It reports whether a row changed.
	NoteSubagent(ctx context.Context, profile, id string, note SubagentNote, now time.Time) (bool, error)
	// CancelExpiredSubagent stores note at auto_note on an owed expired row, clears its debt and stamps the updated time. It reports
	// whether a row changed.
	CancelExpiredSubagent(ctx context.Context, profile, id, note string, now time.Time) (bool, error)
	// CancelManualClaim records a cancel on a row that the own continue of the parent holds, claimed without auto_claim: auto_cancel
	// becomes an object with state and note, which the hand-back of that claim applies, and the updated time is stamped. state is
	// stopped or superseded, and any other state is an invalid_params refusal. It reports whether a row changed.
	CancelManualClaim(ctx context.Context, profile, id string, state SubagentState, note string, now time.Time) (bool, error)
	// ClaimAutoResume is the automatic claim in one transaction. A row that is still resumable, not turned off at auto_off, promised,
	// with exactly attempts spent and attempts below AutoResumeMax, is checked against its parent: when the parent moved on, the row
	// is noted superseded and the answer carries the note; otherwise the row becomes claimed by owner with its updated time and
	// auto_last_at now, auto_attempts one more and auto_claim the parent, and the answer carries the claimed row. Any other row
	// answers neither and writes nothing. An empty parent is a parent that no longer exists.
	ClaimAutoResume(ctx context.Context, profile, id string, attempts int, parent, owner string, now time.Time) (AutoResumeClaim, error)
	// ConfirmAutoStart runs right before a dispatch, in one transaction. It returns an empty string while an automatic continue holds
	// the row with no run started and the parent still wants it. When the parent moved on, it notes the row superseded as an
	// unstarted claim and returns AutoResumeCancel of the note. Any other row, no row and a profile that no longer exists return
	// AutoResumeCancelled.
	ConfirmAutoStart(ctx context.Context, profile, id string) (string, error)
	// SettleAutoRefusal settles a continue that was refused before anything ran, on the row in whatever state it is: cancelled and
	// transient store attempts at auto_attempts, transient also note at auto_note, and permanent stores note at both auto_off and
	// auto_note. auto_claim is removed, and a row that owner holds as claimed returns to resumable while a row of another owner keeps
	// its state. The updated time does not move.
	SettleAutoRefusal(ctx context.Context, profile, id string, kind AutoRefusal, attempts int, note, owner string) error
	// GiveUpAutoResume records that a promised record will not be resumed, in one transaction. An owed resumable or expired row takes
	// reason at auto_gave_up, auto_off and auto_note, and its updated time is stamped; a row that is not owed answers GiveUpNotOwed.
	// Without completion, or when the unit row of completion is gone, the answer is GiveUpNoRoute. When the unit row has another
	// updated time than completion.UnitUpdated, everything rolls back and the answer is GiveUpRouteMoved. Otherwise the completion row
	// is inserted unless a row of the profile has its id, and the answer is GiveUpRecorded; an id that a ledger row of another profile
	// holds rolls everything back and is an admission_conflict refusal for field delegation_id. A completion whose ID or Owner fails
	// the identity check is an invalid_params refusal. A profile that no longer exists answers GiveUpNotOwed.
	GiveUpAutoResume(ctx context.Context, profile, id, reason string, completion *GaveUpCompletion, now time.Time) (GiveUp, error)
	// SupersedeSubagents runs when a person stopped, reset or closed a conversation, in one transaction. Among the rows whose unit_id
	// names a unit that scope selects, every claimed row, every resumable row (only the owed ones with promisedOnly) and every owed
	// expired row is noted superseded with note, an unstarted automatic claim included, or has its expired debt cancelled, or has the
	// cancel recorded for the own continue of the parent that holds it. It returns how many rows changed, and a scope with no field
	// set returns zero without a write.
	SupersedeSubagents(ctx context.Context, profile, note string, scope SupersedeScope, promisedOnly bool) (int, error)
	// DismissSubagent is the stop of the parent on a waiting child it owns, while the row still equals expected, on which the caller
	// judged ownership and eligibility. A row that the own continue of the parent holds records the cancel as stopped and answers
	// DismissRecorded. Otherwise a resumable or superseded row, or one held by an unstarted automatic claim, is noted stopped with note
	// and unpinned, or an owed expired row has its debt cancelled, and the answer is Dismissed. It answers an empty Dismissal when
	// nothing changed or the row moved.
	DismissSubagent(ctx context.Context, profile string, expected *Subagent, note string, now time.Time) (Dismissal, error)
}

// subagentTruthy reports whether v counts as true the way Python tests a value json.loads returns, for any Go value jsonx reads: false
// for None, false, a zero number, empty text and an empty list or object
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

// subagentText returns v as Python's str() writes it: text as it is, an empty string for None, and the repr of any other value
func subagentText(v any) string {
	if jsonx.KindOf(v) == jsonx.KindNone {
		return ""
	}
	if text, err := jsonx.PyStr(v); err == nil {
		return text
	}
	return jsonx.Text(v)
}

// subagentDocument returns doc, or an empty object when doc is nil
func subagentDocument(doc *jsonx.Object) *jsonx.Object {
	if doc == nil {
		return jsonx.NewObject()
	}
	return doc
}
