package authority

import (
	"context"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// The admission ledger stores every session input as a durable row keyed by (principal, session, request_id).
// Exact retries return the existing row, mismatched payloads fail, and queued inputs run one turn at a time in sequence order.

// AdmissionIntent specifies how an input requests delivery to its session and is included in the exact-retry digest.
type AdmissionIntent string

const (
	// IntentQueue schedules the input for its own turn after all prior queued inputs.
	IntentQueue AdmissionIntent = "queue"
	// IntentSteer injects the input into the running turn before the agent's next step.
	IntentSteer AdmissionIntent = "steer"
	// IntentRedirect asks the running turn to stop its current work and follow this input.
	IntentRedirect AdmissionIntent = "redirect"
)

// Intents returns all valid admission intents in column check order.
func Intents() []AdmissionIntent {
	return []AdmissionIntent{IntentQueue, IntentSteer, IntentRedirect}
}

// Check returns nil if i is in Intents, or an invalid_params refusal for intent.
func (i AdmissionIntent) Check() error {
	if slices.Contains(Intents(), i) {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, "intent", "intent must be queue, steer, or redirect")
}

// AdmissionStatus represents an admission's lifecycle state in the status column.
type AdmissionStatus string

const (
	// AdmissionQueued is waiting in the session queue for its turn.
	AdmissionQueued AdmissionStatus = "queued"
	// AdmissionStarted is actively running under OwnerEpoch and Generation.
	AdmissionStarted AdmissionStatus = "started"
	// AdmissionUnknown is a started turn where the process exited or settlement failed; it blocks the queue until ResolveUnknown or Reclaim.
	AdmissionUnknown AdmissionStatus = "unknown"
	// AdmissionTerminal has finished with Outcome set.
	AdmissionTerminal AdmissionStatus = "terminal"
)

// Statuses returns all valid admission statuses in column check order.
func Statuses() []AdmissionStatus {
	return []AdmissionStatus{AdmissionQueued, AdmissionStarted, AdmissionUnknown, AdmissionTerminal}
}

// PendingStatuses returns non-terminal admission statuses: queued, started, and unknown.
func PendingStatuses() []AdmissionStatus {
	return []AdmissionStatus{AdmissionQueued, AdmissionStarted, AdmissionUnknown}
}

// Pending reports whether s is in PendingStatuses.
func (s AdmissionStatus) Pending() bool { return slices.Contains(PendingStatuses(), s) }

// Check returns nil if s is in Statuses, or an invalid_params refusal for status.
func (s AdmissionStatus) Check() error {
	if slices.Contains(Statuses(), s) {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, "status", "status must be queued, started, unknown, or terminal")
}

// AdmissionOutcome records how a terminal admission ended in the outcome column (unconstrained so unknown stored strings still decode).
type AdmissionOutcome string

const (
	// OutcomeCompleted indicates the turn ran to completion.
	OutcomeCompleted AdmissionOutcome = "completed"
	// OutcomeInterrupted indicates the turn stopped early via user cancel, discard, or an uncompleted steer.
	OutcomeInterrupted AdmissionOutcome = "interrupted"
	// OutcomeRejected indicates the session rejected the input.
	OutcomeRejected AdmissionOutcome = "rejected"
	// OutcomeFailed indicates the turn ended with an error.
	OutcomeFailed AdmissionOutcome = "failed"
	// OutcomeCancelled indicates a queued input was withdrawn, replaced, superseded, or folded before starting.
	OutcomeCancelled AdmissionOutcome = "cancelled"
	// OutcomeSteering indicates a queued input passed to the running turn, awaiting turn settlement.
	OutcomeSteering AdmissionOutcome = Steering
	// OutcomeSteered indicates a steered input delivered to a completed turn.
	OutcomeSteered AdmissionOutcome = "steered"
)

// Outcomes returns all admission outcomes written by the store.
func Outcomes() []AdmissionOutcome {
	return []AdmissionOutcome{OutcomeCompleted, OutcomeInterrupted, OutcomeRejected, OutcomeFailed, OutcomeCancelled, OutcomeSteering,
		OutcomeSteered}
}

// CheckSettle validates outcomes accepted by Settle (completed, interrupted, rejected, failed) before reading the store.
func (o AdmissionOutcome) CheckSettle() error {
	switch o {
	case OutcomeCompleted, OutcomeInterrupted, OutcomeRejected, OutcomeFailed:
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, "outcome", "settlement outcome must be completed, interrupted, rejected, or failed")
}

// Admission is a decoded ledger row (excluding raw payload text, digest, and lineage); deleted sessions return retired copies.
type Admission struct {
	// Seq monotonically orders admissions across all sessions and is preserved across exact replays and retirement.
	Seq int64
	// ID is the store-assigned admission ID.
	ID string
	// Request, Principal, and Session uniquely identify a live admission row.
	Request   string
	Principal Principal
	Session   string
	// Payload is the decoded input object, preserving client stamps excluded from the retry digest.
	Payload *jsonx.Object
	Intent  AdmissionIntent
	Status  AdmissionStatus
	// Outcome is empty until Status reaches AdmissionTerminal.
	Outcome AdmissionOutcome
	// OwnerEpoch is the admitting epoch while queued and the executing epoch after Claim (0 when unset; epochs start at 1).
	OwnerEpoch Epoch
	// Generation is the session generation of the turn that started this row (0 before Claim).
	Generation Generation
	// Created is admission time; Started is the latest turn start time (zero before Claim).
	Created, Started time.Time
	// Attempts counts turn starts for this row (initial Claim plus each Reclaim).
	Attempts int
	// Settled is the timestamp when the row last became terminal (zero when non-terminal).
	Settled time.Time
	// Retired is the deletion timestamp for retired rows (zero for live rows).
	Retired time.Time
}

// Fence returns the (OwnerEpoch, Generation) fence required for writes on a started turn.
func (a Admission) Fence() Fence { return Fence{Epoch: a.OwnerEpoch, Generation: a.Generation} }

// SteerReplayed reports whether a is a committed steered input (OutcomeSteering or OutcomeSteered) so retries do not re-deliver.
func (a Admission) SteerReplayed() bool {
	return a.Status == AdmissionTerminal && (a.Outcome == OutcomeSteering || a.Outcome == OutcomeSteered)
}

// ClaimedAdmission pairs a newly claimed row with its claim-time transcript mark and prior queued epoch.
type ClaimedAdmission struct {
	Admission
	// TranscriptMark is the highest message ID in the store at Claim; higher IDs on this session belong to this turn.
	TranscriptMark int64
	// QueuedEpoch is the active OwnerEpoch while queued, restored by ReturnClaim.
	QueuedEpoch Epoch
}

// AdmissionResult pairs an admission with its decoded settlement result.
type AdmissionResult struct {
	Admission Admission
	// Result is the decoded settlement result, or nil if absent.
	Result *jsonx.Object
}

// GateRefusal defines a caller-supplied rejection returned at a verb's gate check (using fault reasons or custom codes like drain).
type GateRefusal struct {
	Reason, Field, Detail string
}

// Refusal constructs the truncated *fault.Refusal for r.
func (r GateRefusal) Refusal() *fault.Refusal { return fault.Refuse(r.Reason, r.Field, r.Detail) }

// Gate returns a Gate that always returns a copy of r.
func (r GateRefusal) Gate() Gate {
	return func() *GateRefusal { return &r }
}

// Gate is an in-memory owner check re-evaluated on every write attempt so mid-retry drains still reject writes; nil is open.
type Gate func() *GateRefusal

// Raise evaluates g and returns its *fault.Refusal if rejected, or nil if open.
func (g Gate) Raise() error {
	if g == nil {
		return nil
	}
	if refused := g(); refused != nil {
		return refused.Refusal()
	}
	return nil
}

// QueueHead identifies the expected front of the session queue for Claim; the zero value claims any head.
type QueueHead struct {
	// Named indicates the caller checked the queue front before Claim; ID is empty if the queue appeared empty.
	Named bool
	ID    string
}

// HeadAt constructs a QueueHead expecting admission id at the front (or an empty queue when id is "").
func HeadAt(id string) QueueHead { return QueueHead{Named: true, ID: id} }

// Moved reports whether current no longer matches h.
func (h QueueHead) Moved(current string) bool { return h.Named && h.ID != current }

// TurnBoundary writes a failed-turn boundary on the session's current transcript during Settle.
type TurnBoundary struct {
	// Notice is the boundary text (defaulting to hedged unknown-effects text when empty), written even on closed transcripts.
	Notice string
	// ReplaceAfter is the claim's TranscriptMark; if a failed-turn boundary above it exists, Notice replaces its text and Display.
	ReplaceAfter *int64
	// Display is optional error-card JSON metadata stored on the boundary for chat reopen rendering.
	Display any
}

// CapturedResult stores an outcome and result captured by an owner before settlement failed, committed by ResolveUnknown.
type CapturedResult struct {
	// Outcome must be completed, interrupted, or failed.
	Outcome AdmissionOutcome
	// Result encodes to a JSON object.
	Result any
}

// Check validates c.Outcome as completed, interrupted, or failed.
func (c CapturedResult) Check() error {
	switch c.Outcome {
	case OutcomeCompleted, OutcomeInterrupted, OutcomeFailed:
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, "outcome", "captured outcome must be completed, interrupted, or failed")
}

// QueuedFold folds a queued completion admission into the incoming admission, cancelling it and transferring automation identities.
// The folded row must remain queued on the same session with only Skip admissions trailing it, or Admit fails with stale_generation.
type QueuedFold struct {
	Admission string
	Skip      []string
}

// APITarget configures API turn session targeting and api_settings persistence.
// A request ID is scoped to one session per principal (including retired rows when ClientKey is true), failing with admission_conflict otherwise.
type APITarget struct {
	Settings any
	// ClientKey marks the request ID as client-supplied so retired rows also reserve it.
	ClientKey bool
}

// TranscriptRewrite represents a /retry transcript rewrite executed atomically inside an admission write.
// Refusals and constraint/type/binding errors convert to RetryRewriteRefused; store I/O or lock errors pass through.
type TranscriptRewrite interface {
	rewrite()
}

// CarrierRewind rewinds Session's transcript to Row for /retry while preserving its compaction summary handoff if Active and Content match.
type CarrierRewind struct {
	Session string
	Row     int64
	Active  []int64
	Content string
}

// ActiveReplace replaces Session's active messages with Messages when Active matches and no turn lease is active.
type ActiveReplace struct {
	Session  string
	Messages []*sessionsv1.Message
	Active   []int64
}

func (CarrierRewind) rewrite() {}
func (ActiveReplace) rewrite() {}

// RetryRewriteRefused indicates a /retry transcript rewrite failed because the transcript changed, a lease is active, or the session closed.
type RetryRewriteRefused struct {
	Session string
	// Text overrides the default error message when non-empty.
	Text string
	// Err is the underlying rewrite error, if any.
	Err error
}

func (e *RetryRewriteRefused) Error() string {
	if e.Text != "" {
		return e.Text
	}
	return "The conversation changed before the retry could replace its last turn, so nothing was resent. Try again."
}

// Unwrap returns the transcript Conflict and any underlying rewrite error.
func (e *RetryRewriteRefused) Unwrap() []error {
	conflict := &fault.Conflict{Entity: "transcript", ID: e.Session, Text: e.Error()}
	if e.Err == nil {
		return []error{conflict}
	}
	return []error{conflict, e.Err}
}

// Unheld is returned by UnheldMedia with unreferenced candidates in input order and the active Held path set.
type Unheld struct {
	Candidates []*jsonx.Object
	Held       map[string]bool
}

// CandidateKind classifies rows in the retired_media table.
type CandidateKind string

const (
	// CandidateMedia references an input or deleted-session media file.
	CandidateMedia CandidateKind = "media"
	// CandidateSpillover references a deleted session's spilled tool output file.
	CandidateSpillover CandidateKind = "spillover"
)

// RetiredCandidate pairs a path-digest key with its decoded metadata value.
type RetiredCandidate struct {
	Key   string
	Value any
}

// AdmissionFilter selects live admissions for Match (and retired API rows when Retired and Request are set).
type AdmissionFilter struct {
	Request   *string
	Admission *string
	Principal *Principal
	Session   *string
	// Retired includes retired API-principal rows matching Request and any other non-nil filters.
	Retired bool
}

// Input describes an admission request passed to Admit and RetiredReplay.
type Input struct {
	// Epoch is the admitting process epoch stored on the queued row until Claim.
	Epoch     Epoch
	Principal Principal
	Session   string
	Request   string
	// Payload encodes to a JSON object stored via StoredObject.
	Payload any
	// Intent defaults to IntentQueue when empty.
	Intent AdmissionIntent
	// Gate is evaluated after the queue cap check; nil is open.
	Gate Gate
	// Replaces cancels a queued row bound to this replacement, failing with admission_started if already started or admission_conflict on mismatch.
	Replaces string
	// Supersedes cancels a queued row on the same session, failing with stale_generation if no longer queued.
	Supersedes string
	// Target configures API turn session targeting and settings persistence, or nil for non-API inputs.
	Target *APITarget
	// Rewrite specifies an optional /retry transcript rewrite.
	Rewrite TranscriptRewrite
	// Hosted checks room membership during admission; nil outside hosted rooms.
	Hosted MemberGuard
	// Fold specifies a queued completion admission to fold into this input, or nil.
	Fold *QueuedFold
}

// Intended returns in.Intent, defaulting to IntentQueue when empty.
func (in Input) Intended() AdmissionIntent {
	if in.Intent == "" {
		return IntentQueue
	}
	return in.Intent
}

// Prepare validates Principal, Session, Request, Intent, and Payload before writing, returning the stored payload JSON and retry digest.
func (in Input) Prepare() (payload, digest string, err error) {
	if err = in.Principal.Check(); err != nil {
		return "", "", err
	}
	if err = Identity("session_id", in.Session); err != nil {
		return "", "", err
	}
	if err = Identity("request_id", in.Request); err != nil {
		return "", "", err
	}
	intent := in.Intended()
	if err = intent.Check(); err != nil {
		return "", "", err
	}
	if payload, err = StoredObject(in.Payload); err != nil {
		return "", "", payloadRefusal(err)
	}
	if digest, err = AdmissionDigest(in.Session, payload, intent); err != nil {
		return "", "", err
	}
	return payload, digest, nil
}

// AdmissionDigest computes the retry fingerprint over session, RetryInput(payload), and intent.
// Decoding from stored payload text ensures split surrogate pairs match their joined character.
func AdmissionDigest(session, payload string, intent AdmissionIntent) (string, error) {
	value, err := jsonx.DecodeLoose([]byte(payload))
	if err != nil {
		return "", fault.Refuse(fault.ReasonInvalidParams, "payload", "stored payload is not valid JSON")
	}
	return Fingerprint(session, map[string]any{"input": RetryInput(value), "intent": string(intent)})
}

// payloadRefusal wraps err as an invalid_params refusal for payload.
func payloadRefusal(err error) *fault.Refusal {
	if refusal, ok := fault.Refused(err); ok && refusal.Detail != "" {
		return fault.Refuse(fault.ReasonInvalidParams, "payload", refusal.Detail)
	}
	return fault.Refuse(fault.ReasonInvalidParams, "payload", "payload must be a JSON object")
}

// Admissions is the session admission ledger returned by Store.Ledger.
// Every method runs as a single transaction or snapshot read; fenced writes reject non-live epochs with stale_epoch.
type Admissions interface {
	// Admit inserts a queued admission or replays an existing row for (Principal, Session, Request), returning whether a row was created.
	// Retired sessions follow RetiredReplay semantics; mismatches return AdmittedConflict, and exceeded queue caps return queue_full.
	Admit(ctx context.Context, in Input) (Admission, bool, error)
	// Claim starts the front queued row on session under a new generation and epoch, returning nil and whether the queue head moved.
	// Blocks with unknown_execution if an unknown admission or worker exists on the session or its lineage.
	Claim(ctx context.Context, epoch Epoch, session string, gate Gate, head QueueHead) (*ClaimedAdmission, bool, error)
	// ReturnClaim rolls back a claim if the turn never started, restoring the row to queued under queuedEpoch and decrementing generation.
	ReturnClaim(ctx context.Context, fence Fence, admission string, queued Epoch) (Admission, error)
	// Settle finishes a started turn under fence, storing result, updating steered transfers, writing any TurnBoundary, and bumping revision.
	Settle(ctx context.Context, fence Fence, admission string, outcome AdmissionOutcome, result any, transfers map[string]bool,
		boundary *TurnBoundary) (Admission, error)
	// Cancel withdraws a queued admission as OutcomeCancelled; already-terminal non-steering rows return unchanged.
	Cancel(ctx context.Context, epoch Epoch, admission string) (Admission, error)
	// Steer commits a queued admission to the active turn under fence with OutcomeSteering, returning whether it changed.
	Steer(ctx context.Context, fence Fence, admission string) (Admission, bool, error)
	// RevertSteer re-queues a steered admission bound to fence if its text was never delivered to the agent.
	RevertSteer(ctx context.Context, fence Fence, admission string) (bool, error)
	// MarkUnknown marks a started turn under fence as AdmissionUnknown after settlement failure, settling or re-queuing transfers.
	MarkUnknown(ctx context.Context, fence Fence, admission string, transfers map[string]bool) (AdmissionStatus, error)
	// RehomeQueued moves queued inputs with a principal matching prefix from session from to session to, rekeying digests to to.
	RehomeQueued(ctx context.Context, epoch Epoch, from, to, prefix string) ([]string, error)
	// RetargetAutomation updates queued local_automation_v1.target values matching from to to for principal on session.
	RetargetAutomation(ctx context.Context, epoch Epoch, session string, principal Principal, from []string, to string) ([]string, error)
	// CarryQueued moves queued admissions from session from to successor session to, updating chat routes and session revisions.
	CarryQueued(ctx context.Context, epoch Epoch, from, to string, admissions []string) ([]string, error)
	// Recover marks started admissions and active worker executions from retired epochs as unknown and resolves bound steers as interrupted.
	Recover(ctx context.Context, epoch Epoch) (int, error)
	// ResolveUnknown terminates an unknown turn (for /discard or captured owner results), closes the transcript, and unblocks the queue.
	ResolveUnknown(ctx context.Context, epoch Epoch, admission string, generation Generation, notice string,
		captured *CapturedResult) (Admission, error)
	// Reclaim restarts an unknown admission under a new generation and epoch, terminating prior worker attempts and reserving a new worker.
	Reclaim(ctx context.Context, epoch Epoch, admission string) (Admission, Fence, error)
	// CompactAPIPayloads rewrites eligible terminal API admission payloads in compacted form while preserving their retry digests.
	CompactAPIPayloads(ctx context.Context, admissions []string) (int, error)
	// UnheldMedia returns references from refs no longer referenced by pending rows, API media, live hosted prompts, or retained messages.
	UnheldMedia(ctx context.Context, refs []*jsonx.Object, after int64, retain bool, root string) (Unheld, error)
	// RecordRetiredMedia stores refs as retirement candidates keyed by path digest (first write wins).
	RecordRetiredMedia(ctx context.Context, refs []*jsonx.Object) error
	// DropRetiredCandidates deletes retired_media entries for keys after their files have been removed.
	DropRetiredCandidates(ctx context.Context, keys []string) error

	// Find returns the live row for (principal, session, request), or nil if absent (excluding retired copies).
	Find(ctx context.Context, principal Principal, session, request string) (*Admission, error)
	// Match returns live rows matching filter in sequence order, followed by matching retired API rows when filter.Retired is true.
	Match(ctx context.Context, filter AdmissionFilter) ([]Admission, error)
	// List returns admissions for session in sequence order (only pending rows when pending is true).
	List(ctx context.Context, session string, pending bool) ([]Admission, error)
	// Get returns the live admission, its retired copy, or nil.
	Get(ctx context.Context, admission string) (*Admission, error)
	// Latest returns the newest admission on session with a payload containing the top-level key marker, or nil.
	Latest(ctx context.Context, session, marker string) (*Admission, error)
	// SettledResult returns the admission and its decoded result; with fence, rejects wrong fences and missing results on terminal rows.
	SettledResult(ctx context.Context, admission string, fence *Fence) (*AdmissionResult, error)
	// RetiredReplay looks up an exact retry on a deleted session from retired copies without authorizing writes, returning nil if live.
	RetiredReplay(ctx context.Context, in Input) (*Admission, error)
	// PendingTargets returns distinct sessions having an admission in statuses (filtered by principal when non-nil).
	PendingTargets(ctx context.Context, statuses []AdmissionStatus, principal *Principal) (map[string]bool, error)
	// ListUnknown returns all unknown admissions in sequence order with Created, Started, and Attempts populated.
	ListUnknown(ctx context.Context) ([]Admission, error)
	// HasPending reports whether any session in sessions (or any session if empty) has an admission in statuses (any if nil).
	HasPending(ctx context.Context, sessions []string, statuses []AdmissionStatus) (bool, error)
	// Busy reports whether session has pending admissions or session/target has active or unknown worker executions.
	Busy(ctx context.Context, session, target string) (bool, error)
	// WebhookPayloads returns payloads of non-automation signed webhook inputs targeting chat.
	WebhookPayloads(ctx context.Context, chat string) ([]*jsonx.Object, error)
	// UnfinalizedWebhooks returns IDs of terminal webhook inputs with a generation for active webhook sessions.
	UnfinalizedWebhooks(ctx context.Context) ([]string, error)
	// TerminalIDs returns the subset of admissions that are terminal (live or retired).
	TerminalIDs(ctx context.Context, admissions []string) (map[string]bool, error)
	// CompactionCandidates returns IDs of terminal API admissions still carrying inline images or non-Responses client history.
	CompactionCandidates(ctx context.Context) ([]string, error)
	// HistoryMentions returns the highest message ID in the store and refs paths matched by <sha256>/<name> tails in messages.
	HistoryMentions(ctx context.Context, refs []*jsonx.Object) (int64, map[string]bool, error)
	// SettledMedia returns attachments_v1 and native_text_v1 media lists from terminal admissions, one slice per row.
	SettledMedia(ctx context.Context) ([][]*jsonx.Object, error)
	// RetiredCandidates returns all retired_media candidates of kind in key order.
	RetiredCandidates(ctx context.Context, kind CandidateKind) ([]RetiredCandidate, error)
}
