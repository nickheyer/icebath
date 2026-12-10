package authority

import (
	"context"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The admission ledger keeps every input sent to a session as one durable row of the admissions table, from its acceptance until well
// after its turn ends. The principal, the session and the request id key the row, so an exact retry answers with the row it made, and
// another payload under the same key is refused. A session runs its queued inputs in sequence order, one turn at a time: a claim starts
// the oldest under a new session generation and the epoch of the claiming process, and a settlement ends it with an outcome and a
// stored result. A turn whose process died, or whose settlement failed, is unknown and blocks the queue until ResolveUnknown ends it or
// Reclaim starts it again.

// AdmissionIntent says how an input asks to reach its session. The intent column stores it, and the exact-retry digest covers it.
type AdmissionIntent string

const (
	// IntentQueue asks for a turn of its own, after every input queued before it
	IntentQueue AdmissionIntent = "queue"
	// IntentSteer asks to join the running turn as a correction the agent reads before its next step
	IntentSteer AdmissionIntent = "steer"
	// IntentRedirect asks the running turn to drop what it was doing and follow this input
	IntentRedirect AdmissionIntent = "redirect"
)

// Intents returns every intent, in the order of the check on the intent column.
func Intents() []AdmissionIntent {
	return []AdmissionIntent{IntentQueue, IntentSteer, IntentRedirect}
}

// Check returns nil when i is one of Intents, and otherwise an invalid_params refusal for intent.
func (i AdmissionIntent) Check() error {
	if slices.Contains(Intents(), i) {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, "intent", "the intent is not queue, steer or redirect")
}

// AdmissionStatus is where an admission stands, stored in the status column.
type AdmissionStatus string

const (
	// AdmissionQueued waits in the session queue for its turn
	AdmissionQueued AdmissionStatus = "queued"
	// AdmissionStarted is the running turn of its session, owned by the epoch and the generation on the row
	AdmissionStarted AdmissionStatus = "started"
	// AdmissionUnknown is a started turn whose process died or whose settlement failed, so nobody knows how it ended. It blocks the
	// session queue until ResolveUnknown ends it or Reclaim starts it again
	AdmissionUnknown AdmissionStatus = "unknown"
	// AdmissionTerminal has ended, and its outcome says how
	AdmissionTerminal AdmissionStatus = "terminal"
)

// Statuses returns every status, in the order of the check on the status column.
func Statuses() []AdmissionStatus {
	return []AdmissionStatus{AdmissionQueued, AdmissionStarted, AdmissionUnknown, AdmissionTerminal}
}

// PendingStatuses returns the statuses of an admission whose turn has not ended: queued, started and unknown.
func PendingStatuses() []AdmissionStatus {
	return []AdmissionStatus{AdmissionQueued, AdmissionStarted, AdmissionUnknown}
}

// Pending reports whether s is one of PendingStatuses.
func (s AdmissionStatus) Pending() bool { return slices.Contains(PendingStatuses(), s) }

// Check returns nil when s is one of Statuses, and otherwise an invalid_params refusal for status.
func (s AdmissionStatus) Check() error {
	if slices.Contains(Statuses(), s) {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, "status", "the status is not queued, started, unknown or terminal")
}

// AdmissionOutcome says how a terminal admission ended, stored in the outcome column. The column has no check, so a record carries the
// stored text as it is, and an outcome outside the list below still reads back.
type AdmissionOutcome string

const (
	// OutcomeCompleted is a turn that ran to its end
	OutcomeCompleted AdmissionOutcome = "completed"
	// OutcomeInterrupted is a turn stopped before its end: by a person, by a discard, or as a passed input whose turn did not complete
	OutcomeInterrupted AdmissionOutcome = "interrupted"
	// OutcomeRejected is an input its session refused to run
	OutcomeRejected AdmissionOutcome = "rejected"
	// OutcomeFailed is a turn that ended with an error
	OutcomeFailed AdmissionOutcome = "failed"
	// OutcomeCancelled is a queued input withdrawn, replaced, superseded or folded into another before its turn
	OutcomeCancelled AdmissionOutcome = "cancelled"
	// OutcomeSteering is a queued input passed to the running turn of its session and still waiting for that turn to decide it. It stays
	// bound to the epoch and the generation of that turn until the turn settles
	OutcomeSteering AdmissionOutcome = Steering
	// OutcomeSteered is a passed input whose text reached a turn that completed
	OutcomeSteered AdmissionOutcome = "steered"
)

// Outcomes returns every outcome the store writes.
func Outcomes() []AdmissionOutcome {
	return []AdmissionOutcome{OutcomeCompleted, OutcomeInterrupted, OutcomeRejected, OutcomeFailed, OutcomeCancelled, OutcomeSteering,
		OutcomeSteered}
}

// CheckSettle returns nil when o is an outcome Settle writes: completed, interrupted, rejected or failed. Otherwise it returns an
// invalid_params refusal for outcome, which Settle answers before it reads anything.
func (o AdmissionOutcome) CheckSettle() error {
	switch o {
	case OutcomeCompleted, OutcomeInterrupted, OutcomeRejected, OutcomeFailed:
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, "outcome", "a settlement ends completed, interrupted, rejected or failed")
}

// Admission is one ledger row as callers read it: every column but the stored payload text, its digest and the lineage, with the
// payload decoded. A row of a deleted session reads from its retired copy: terminal, with its sequence number, identity, intent,
// outcome and fence kept, an empty payload, no creation time, start time, attempt count or settlement time, and the time it was retired.
type Admission struct {
	// Seq orders admissions across every session. It only grows, an exact replay keeps it, and a retired copy keeps it, so no later
	// admission ever takes a number again
	Seq int64
	// ID is the admission id the store minted
	ID string
	// Request, Principal and Session are the identity of the row: no two live rows share all three
	Request   string
	Principal Principal
	Session   string
	// Payload is the stored input as jsonx.DecodeLoose reads it back. It keeps the client stamp that the digest leaves out
	Payload *jsonx.Object
	Intent  AdmissionIntent
	Status  AdmissionStatus
	// Outcome is empty until the row is terminal
	Outcome AdmissionOutcome
	// OwnerEpoch is the epoch that admitted the row while it is queued, and the epoch that runs or ran its turn after a claim. Zero
	// stands for none, because the store numbers epochs from 1
	OwnerEpoch Epoch
	// Generation is the session generation of the turn that started the row, a passed input included, and zero before a claim, because
	// a claim moves the session to generation 1 or above
	Generation Generation
	// Created is when the row was admitted, and Started is when its turn last started, zero before a claim
	Created, Started time.Time
	// Attempts counts the starts of the row: its claim and every Reclaim after it
	Attempts int
	// Settled is when the row last became terminal, zero while it is not terminal
	Settled time.Time
	// Retired is when the session of the row was deleted, zero for a live row
	Retired time.Time
}

// Fence returns the owner epoch and the generation of a, the fence every write for a started turn presents.
func (a Admission) Fence() Fence { return Fence{Epoch: a.OwnerEpoch, Generation: a.Generation} }

// SteerReplayed reports whether a is a passed input already committed: terminal with outcome steering, still waiting for its turn, or
// steered. An exact retry of the steer answers with the row and passes nothing twice.
func (a Admission) SteerReplayed() bool {
	return a.Status == AdmissionTerminal && (a.Outcome == OutcomeSteering || a.Outcome == OutcomeSteered)
}

// ClaimedAdmission is the row a claim started, with what the claim saw.
type ClaimedAdmission struct {
	Admission
	// TranscriptMark is the highest message id in the store at the claim. Message ids only grow, across every session, so a message
	// above the mark on the session was written by this turn
	TranscriptMark int64
	// QueuedEpoch is the owner epoch the row held while it was queued, which ReturnClaim puts back
	QueuedEpoch Epoch
}

// AdmissionResult is an admission and the result its settlement stored, read together.
type AdmissionResult struct {
	Admission Admission
	// Result is the stored result, decoded, and nil when the row has none
	Result *jsonx.Object
}

// GateRefusal is an owner check the caller decided: a verb that takes it returns the refusal at its gate point. The reason is one of the
// fault reasons or a code of the caller's own, such as the drain of the process that runs the session.
type GateRefusal struct {
	Reason, Field, Detail string
}

// Refusal returns the refusal a verb returns for r: its reason, with the field and the detail cut the way fault.Refuse cuts them.
func (r GateRefusal) Refusal() *fault.Refusal { return fault.Refuse(r.Reason, r.Field, r.Detail) }

// Gate returns a gate that always answers a copy of r, for a check the caller decided before the call.
func (r GateRefusal) Gate() Gate {
	return func() *GateRefusal { return &r }
}

// Gate is the owner check a verb answers at a fixed point inside its write. The verb calls it again on every attempt of the write, so a
// drain that began while the write waited for the store still refuses it. A gate reads the memory of the owner process and never the
// store. It answers nil when the check passes, and a nil Gate is open.
type Gate func() *GateRefusal

// Raise returns nil when g is nil or answers nil now, and otherwise the refusal it answers.
func (g Gate) Raise() error {
	if g == nil {
		return nil
	}
	if refused := g(); refused != nil {
		return refused.Refusal()
	}
	return nil
}

// QueueHead names the row a claim expects at the front of the session queue. The zero QueueHead claims whatever row is at the front.
type QueueHead struct {
	// Named reports that the caller checked the front of the queue before the claim. ID is the admission it saw there, and empty when
	// it saw no queued row
	Named bool
	ID    string
}

// HeadAt returns the head for a caller that saw the admission id at the front of the queue, or saw no queued row when id is empty.
func HeadAt(id string) QueueHead { return QueueHead{Named: true, ID: id} }

// Moved reports whether the front of the queue moved away from h. Current is the admission at the front now, empty when no row is
// queued. A claim that finds the head moved starts nothing, and the caller checks the new front before it claims again.
func (h QueueHead) Moved(current string) bool { return h.Named && h.ID != current }

// TurnBoundary closes a turn that ended without its own last word: Settle writes a failed-turn boundary for it, in the same write, on
// the current transcript of the session, the newest session along its line of resets and compressions.
type TurnBoundary struct {
	// Notice is the boundary text, and the hedged text for a turn with unknown effects when it is empty. The boundary is written even
	// when the transcript already ends closed, because the transcript has to say why the turn ended
	Notice string
	// ReplaceAfter is the transcript mark of the claim, nil for none. When the transcript ends in a failed-turn boundary above the mark,
	// that boundary belongs to this turn, and the notice replaces its text and display metadata instead of adding a second boundary
	ReplaceAfter *int64
	// Display is the error card the boundary carries as display metadata, a JSON object with the error and where it showed, so a chat
	// opened again draws the card from history. Nil carries none
	Display any
}

// CapturedResult is the result an owner captured for its turn before its settlement write failed. ResolveUnknown commits it.
type CapturedResult struct {
	// Outcome is completed, interrupted or failed
	Outcome AdmissionOutcome
	// Result is the captured result, any value that encodes to a JSON object
	Result any
}

// Check returns nil when the captured outcome is completed, interrupted or failed, and otherwise an invalid_params refusal for outcome.
func (c CapturedResult) Check() error {
	switch c.Outcome {
	case OutcomeCompleted, OutcomeInterrupted, OutcomeFailed:
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, "outcome", "a captured result ends completed, interrupted or failed")
}

// QueuedFold folds a completion that waits in the queue into the input being admitted. The folded row must still be queued on the same
// session with no queued row after it but those in Skip, the ticks the finishing process withdraws right after, else stale_generation.
// The folded row is cancelled, its text becomes the folded marker and its automation record drops its identities, which ride the new
// input in their place.
type QueuedFold struct {
	Admission string
	Skip      []string
}

// APITarget is the target claim of an API turn. One request id of an API client names one session: the admission is refused as
// admission_conflict while a row of the same principal carries the request id for another session, and, when ClientKey is set, while
// a retired row of the same principal does too. Settings are the API settings of the session, any value that encodes to a JSON object,
// written into the model config of the session under api_settings in the same write, for the later turns the session runs without a
// payload of their own.
type APITarget struct {
	Settings any
	// ClientKey reports that the request id is the client's own key and not one the server minted, so a retired row spends it too
	ClientKey bool
}

// TranscriptRewrite is the rewrite of the transcript that a /retry runs inside its admission write: a CarrierRewind or an ActiveReplace.
// When the transcript moved since the caller planned the rewrite, the admission is refused with a RetryRewriteRefused and nothing is
// written. A refusal is returned as it is, and so is a store failure that is no fault of the rewrite's own statements, such as a
// busy or damaged database; a constraint, type, size or binding failure of those statements is a RetryRewriteRefused too.
type TranscriptRewrite interface {
	rewrite()
}

// CarrierRewind rewinds the transcript of Session to the message Row, the one a /retry sends again, and keeps the summary handoff a
// compaction carrier holds. It applies only while the active message ids are still Active and the text of Row is still Content.
type CarrierRewind struct {
	Session string
	Row     int64
	Active  []int64
	Content string
}

// ActiveReplace replaces the active messages of the transcript of Session with Messages. It applies only while the active message ids
// are still Active and no turn lease is live on the session.
type ActiveReplace struct {
	Session  string
	Messages []*sessionsv1.Message
	Active   []int64
}

func (CarrierRewind) rewrite() {}
func (ActiveReplace) rewrite() {}

// RetryRewriteRefused is a /retry rewrite that no longer applies: the transcript changed since the caller read it, a turn lease is live
// on the session, or the session closed. The admission was refused with it and nothing was written. errors.As finds the Conflict on the
// transcript in its chain, and errors.Is matches it against fault.ErrConflict and against the failure of the rewrite.
type RetryRewriteRefused struct {
	Session string
	// Text replaces the usual sentence when it is set
	Text string
	// Err is the failure of the rewrite, when there is one
	Err error
}

func (e *RetryRewriteRefused) Error() string {
	if e.Text != "" {
		return e.Text
	}
	return "The conversation changed before the retry could replace its last turn, so nothing was sent again. Try the retry again."
}

// Unwrap returns the conflict on the transcript, then the failure of the rewrite when there is one.
func (e *RetryRewriteRefused) Unwrap() []error {
	conflict := &fault.Conflict{Entity: "transcript", ID: e.Session, Text: e.Error()}
	if e.Err == nil {
		return []error{conflict}
	}
	return []error{conflict, e.Err}
}

// Unheld is the answer of UnheldMedia: the references nothing holds, in the order given, and every held path.
type Unheld struct {
	Candidates []*jsonx.Object
	Held       map[string]bool
}

// CandidateKind is the kind of a retirement candidate in the retired_media table.
type CandidateKind string

const (
	// CandidateMedia is a media file an input or a deleted session pointed at
	CandidateMedia CandidateKind = "media"
	// CandidateSpillover is a file a long tool result of a deleted session was written to
	CandidateSpillover CandidateKind = "spillover"
)

// RetiredCandidate is one retirement candidate: its key, the digest of its path, and its stored value decoded.
type RetiredCandidate struct {
	Key   string
	Value any
}

// AdmissionFilter selects live rows for Match. A nil field is not applied, and every field that is set must match.
type AdmissionFilter struct {
	Request   *string
	Admission *string
	Principal *Principal
	Session   *string
	// Retired adds, after the live rows, the retired rows of API principals that carry Request and match the other fields that are set.
	// It applies only when Request is set
	Retired bool
}

// Input is one input sent to a session, as Admit and RetiredReplay take it.
type Input struct {
	// Epoch is the epoch of the admitting process, which the queued row keeps as its owner epoch until a claim
	Epoch     Epoch
	Principal Principal
	Session   string
	Request   string
	// Payload is the input: any value that encodes to a JSON object. The row stores it in the form StoredObject writes
	Payload any
	// Intent is how the input asks to reach the session. Empty is IntentQueue
	Intent AdmissionIntent
	// Gate is the owner check Admit answers after the queue cap, nil for none
	Gate Gate
	// Replaces is the id of a queued row this input replaces, empty for none. The row must still be queued, else admission_started. It
	// is cancelled and the replacement is bound to it, so an exact replay of this input answers only while it names the same row, and
	// admission_conflict otherwise
	Replaces string
	// Supersedes is the id of a queued row on the same session that this input supersedes, empty for none. The row must still be queued
	// on the session, else stale_generation, and it is cancelled
	Supersedes string
	// Target is the target claim of an API turn, nil for every other input
	Target *APITarget
	// Rewrite is the /retry rewrite of the transcript, nil for none
	Rewrite TranscriptRewrite
	// Hosted is the member guard of a hosted room, nil for an input from outside a room. Admit calls Ready before its write begins,
	// Hold with GuardSubmit inside it at the place of Hosted among the extras, and the release after the write commits or rolls back. A
	// member the check refuses is the MemberRefused refusal, and Admit returns it and any other error of the guard as they come
	Hosted MemberGuard
	// Fold is the queued completion this input folds in, nil for none
	Fold *QueuedFold
}

// Intended returns the intent the row takes: Intent, or IntentQueue when Intent is empty.
func (in Input) Intended() AdmissionIntent {
	if in.Intent == "" {
		return IntentQueue
	}
	return in.Intent
}

// Prepare runs the checks every backend makes before it opens the admission write, in this order: the principal, the session and the
// request id as identity texts, the intent, and the payload, which must encode to a JSON object. Each failure is an invalid_params
// refusal for its field. An epoch has no check here, because the store fence answers it. Prepare returns the payload text the row
// stores, in the form StoredObject writes, and the digest the row keys its exact retries by: AdmissionDigest over that text.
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

// AdmissionDigest returns the digest an admission row keys its exact retries by: the Fingerprint for session over the object with the
// input, RetryInput of the payload, under "input" and the intent under "intent". The payload is read back from payload, the text the row
// stores, so a split surrogate pair and its character are one input, the same way the stored row reads. Admit, RetiredReplay,
// RehomeQueued and RetargetAutomation all key rows with it, so the digest moves only when the session, the input without its client
// stamp, or the intent changes. Text that is not JSON is an invalid_params refusal for payload, and refusals from Fingerprint pass
// through.
func AdmissionDigest(session, payload string, intent AdmissionIntent) (string, error) {
	value, err := jsonx.DecodeLoose([]byte(payload))
	if err != nil {
		return "", fault.Refuse(fault.ReasonInvalidParams, "payload", "the stored payload is not JSON text")
	}
	return Fingerprint(session, map[string]any{"input": RetryInput(value), "intent": string(intent)})
}

// payloadRefusal returns the invalid_params refusal for the payload field, with the detail of err when err carries a refusal
func payloadRefusal(err error) *fault.Refusal {
	if refusal, ok := fault.Refused(err); ok && refusal.Detail != "" {
		return fault.Refuse(fault.ReasonInvalidParams, "payload", refusal.Detail)
	}
	return fault.Refuse(fault.ReasonInvalidParams, "payload", "the payload is not a JSON object")
}

// Admissions is the admission ledger of a store, which Store.Ledger returns. Every verb is one transaction: a write commits whole or
// not at all, and a read sees one snapshot. Every write that takes an epoch fences it first, and an epoch that is not the live epoch of
// the calling process is refused as stale_epoch. A write on one session then refuses a missing session as not_found, and a session that
// another live process runs the way every store write to it is refused.
//
// Every root turn whose input came from outside the process is admitted, with the principal of its sender: a message a person typed,
// an API request, a chat app message, a webhook, a scheduled run, a kanban dispatch, /bg, a steer, a requeue, a goal continuation, a
// resend, and a job run that carries its own settings in its payload. A turn the process issues for itself from another durable
// record, such as a notice, a background result, a goal check or /compact, is a worker execution without an admission.
type Admissions interface {
	// Admit admits one input and reports whether this call created its row. Before the write it runs Input.Prepare. On a deleted session
	// it answers as RetiredReplay does: an exact retry gets the retired copy and false, an identity the session never admitted is
	// not_found, and another digest is the AdmittedConflict refusal. Then one write, in this order: the epoch fence; the session; the
	// row with the same principal, session and request id, where another digest is the AdmittedConflict refusal and the same digest
	// answers that row and false, also after it went terminal, after the Replaces check alone; the queue cap, queue_full once QueueMax
	// rows are queued, also while the queue waits behind an unknown turn; the gate; then Replaces, Supersedes, Target, Rewrite, Hosted
	// and Fold, in that order; then the insert of a queued row owned by the epoch, with no generation, its creation time and the next
	// sequence number. A refusal at any point writes nothing.
	Admit(ctx context.Context, in Input) (Admission, bool, error)
	// Claim starts the row at the front of the session queue under a new generation and the caller's epoch. In one write: the epoch
	// fence; the gate; the session; an unknown admission on the session, or an unknown worker execution on the session or its lineage,
	// is unknown_execution; a started admission, or a registered or running worker execution on the session or its lineage, answers nil
	// and false; a head other than the zero QueueHead that Moved reports answers nil and true; an empty queue answers nil and false. The
	// claim moves the session generation forward by one and starts the row under the caller's epoch and that generation, with its start
	// time and one more attempt.
	Claim(ctx context.Context, epoch Epoch, session string, gate Gate, head QueueHead) (*ClaimedAdmission, bool, error)
	// ReturnClaim undoes a claim whose turn never started. In one write: the epoch fence; the row, not_found; a row that is queued with
	// no generation answers unchanged; otherwise the row must be started under fence, the session must be at the generation of fence,
	// and no worker execution and no passed input may be bound to fence, else stale_generation. The row reads again as it did before
	// the claim: queued at its place in the queue, owned by queued, with no generation, no start time and the attempt count it had. The
	// session generation goes back by one, and the revision does not move.
	ReturnClaim(ctx context.Context, fence Fence, admission string, queued Epoch) (Admission, error)
	// Settle ends a started turn. Before the write, outcome must pass CheckSettle. In one write: the epoch fence; the row, not_found;
	// its session, not_found; the row must be started under fence and the session at the generation of fence, else stale_generation,
	// which also answers a second settlement. Then the worker executions of the turn end, boundary closes the turn on the current
	// transcript when it is set, result is stored compacted when it is set, the row becomes terminal with outcome, and each passed input
	// in transfers settles: one whose text was delivered becomes steered when outcome is completed and interrupted otherwise, and one
	// never delivered is queued again at its place. The session revision moves forward by one. Any refusal or failure rolls the whole
	// settlement back.
	Settle(ctx context.Context, fence Fence, admission string, outcome AdmissionOutcome, result any, transfers map[string]bool,
		boundary *TurnBoundary) (Admission, error)
	// Cancel withdraws a queued input. In one write: the epoch fence; the row, not_found; an unknown row is unknown_execution; a started
	// row, and a passed input whose turn has not decided it, is stale_generation; a queued row becomes terminal cancelled; any other
	// terminal row answers unchanged.
	Cancel(ctx context.Context, epoch Epoch, admission string) (Admission, error)
	// Steer passes a queued input to the running turn of its session. In one write: the epoch fence; the row, not_found; a passed input
	// already committed, which SteerReplayed reports, answers itself and false; a row that is not queued is admission_started; no
	// started row on its session under fence is session_idle; otherwise the row becomes terminal with OutcomeSteering, bound to fence,
	// and answers true. The settlement of the turn decides it later.
	Steer(ctx context.Context, fence Fence, admission string) (Admission, bool, error)
	// RevertSteer queues a passed input again at its place in the queue, when its text never reached the agent of the turn. In one
	// write: the epoch fence; then false when the input is no longer bound to fence, because the settlement of the turn already decided
	// it.
	RevertSteer(ctx context.Context, fence Fence, admission string) (bool, error)
	// MarkUnknown marks the caller's started turn unknown after its settlement failed. In one write: the epoch fence; the row, not_found;
	// a row with another owner epoch or generation than fence is stale_generation; a terminal or unknown row answers its status; a row
	// that is not started is stale_generation; otherwise the row becomes unknown, each passed input in transfers settles, delivered ones
	// interrupted and the others queued again at their places, and the session revision moves forward by one.
	MarkUnknown(ctx context.Context, fence Fence, admission string, transfers map[string]bool) (AdmissionStatus, error)
	// RehomeQueued moves the queued inputs of the session from whose principal starts with prefix to the session to, when a reset or a
	// compression moves a conversation on. Before the write, from, to and prefix must be identity texts. In one write: the epoch fence;
	// the session to, not_found; nothing moves while from has an unknown row; each moved row keeps its id, its request id and its
	// sequence number, so the queue order and exact retries survive, and its digest is keyed to the new session. When any row moved,
	// the revisions of both sessions move forward by one. It returns the moved ids in queue order.
	RehomeQueued(ctx context.Context, epoch Epoch, from, to, prefix string) ([]string, error)
	// RetargetAutomation points the queued automation inputs of principal on session, whose local_automation_v1.target is one of from,
	// at to, when a reset moves a local conversation to a new transcript. Before the write, session, principal, to and every entry of
	// from must be identity texts. In one write: the epoch fence; the session to, not_found; nothing moves while session has an unknown
	// row; each moved row keeps its id, its request id and its sequence number, its payload takes the new target, and its digest is keyed
	// again on session, which still owns the queue. When any row moved, the session revision moves forward by one. It returns the moved
	// ids in queue order.
	RetargetAutomation(ctx context.Context, epoch Epoch, session string, principal Principal, from []string, to string) ([]string, error)
	// CarryQueued moves the queued inputs named by admissions from the session from to the session to that succeeds it, when a chat starts
	// over in a new session because from outgrew the model's context window and what waited behind its last turn goes on there. Before the
	// write, from, to and every admission must be identity texts. In one write: the epoch fence; the session to, not_found; the session
	// from, not_found; to must succeed from, else admission_conflict: another session of the same profile and the same chat, its session
	// key, that started no earlier than from and has not ended; nothing moves while from has an unknown row; a named row that is
	// not queued on from stays where it is, and so does one whose sender and request id to holds already; a from that another live process
	// runs is refused before anything moves. Each moved row keeps its id, its request id and its sequence number, so the queue order and
	// exact retries survive, its lineage starts again at to, and its digest is keyed to to. The chat's routes that named from name to in the
	// same write. When any row moved, the revisions of both sessions move forward by one. It returns the moved ids in queue order.
	CarryQueued(ctx context.Context, epoch Epoch, from, to string, admissions []string) ([]string, error)
	// Recover takes over the work of every retired epoch, which BeginEpoch retires for a dead process and for an earlier run of the
	// calling process. In one write: the epoch fence; the child executions of those epochs end; their other live executions become
	// unknown; passed inputs still bound to their turns settle interrupted and are never replayed; their started admissions become
	// unknown. It returns the count of admissions it marked. Work of the caller's epoch and of other live processes is untouched,
	// nothing is ever queued again, and a second call finds nothing left.
	Recover(ctx context.Context, epoch Epoch) (int, error)
	// ResolveUnknown ends an unknown turn for good: the /discard of a turn cut short, and the settlement an owner makes for a turn it
	// lost track of. In one write: the epoch fence; the row, not_found; a row already terminal at generation, interrupted or with a
	// stored result, answers unchanged; a row that is not unknown at generation is stale_generation. When captured is set and the owner
	// epoch of the row is the caller's, the captured outcome, which must pass CapturedResult.Check, and its result commit; otherwise the
	// outcome is interrupted. The current transcript is then closed: with notice as a failed-turn boundary when notice is set and no
	// captured result committed, written even when the transcript already ends closed, and otherwise with the hedged boundary, written
	// only when the transcript ends open, on a message the user sent or on a tool call with no result. The worker executions of the turn
	// end, the row becomes terminal, the session revision moves forward by one, and the queue can claim again.
	ResolveUnknown(ctx context.Context, epoch Epoch, admission string, generation Generation, notice string,
		captured *CapturedResult) (Admission, error)
	// Reclaim starts an unknown turn again, for /continue and for the automatic pick-up of a turn its process lost. In one write: the
	// epoch fence; the row, not_found; its session, not_found; a row that is not unknown is stale_generation; an owner epoch that is
	// neither retired nor the caller's belongs to a live process that decides about its own turn, runtime_coordination_required; another
	// unknown admission on the session, or another unknown execution on the session or its lineage, is unknown_execution; another
	// started admission or a live execution on the session is session_busy. Then the session generation moves forward by one, the row
	// becomes started under the caller's epoch and that generation with a new start time and one more attempt, every execution of its
	// earlier attempts that has not ended ends, a new execution admission-worker:<id>#<attempts> is reserved, and the session revision
	// moves forward by one. It returns the row and the fence every write of the continued turn presents.
	Reclaim(ctx context.Context, epoch Epoch, admission string) (Admission, Fence, error)
	// CompactAPIPayloads rewrites the payloads of the given rows that are still compaction candidates, in one write: each row is read
	// again under the candidate rule of CompactionCandidates and stored with its compacted payload when compaction changes it. The
	// digest stays, so an exact retry still answers. It returns the count of rows written, and an empty list writes nothing.
	CompactAPIPayloads(ctx context.Context, admissions []string) (int, error)
	// UnheldMedia returns which of refs nothing holds any more, inside one write that writes nothing, so no admission commits while the
	// held set is read. A reference is a JSON object with the file at path and the digest of its content at sha256. Held are the media
	// of every row that is not terminal, the API media of every row, the documents the live hosted prompts name under root, and, when
	// retain is set, every path a message above the message id after mentions. A reference without a path is a permanent store error.
	UnheldMedia(ctx context.Context, refs []*jsonx.Object, after int64, retain bool, root string) (Unheld, error)
	// RecordRetiredMedia records refs as media retirement candidates keyed by the digest of their paths, in one write. The first record
	// of a path wins.
	RecordRetiredMedia(ctx context.Context, refs []*jsonx.Object) error
	// DropRetiredCandidates deletes the retirement candidates with the given keys in one write, once the collector removed their files.
	DropRetiredCandidates(ctx context.Context, keys []string) error

	// Find returns the live row at its exact identity, and nil when there is none. A retired copy is not returned.
	Find(ctx context.Context, principal Principal, session, request string) (*Admission, error)
	// Match returns the live rows that filter selects, in sequence order, then the retired rows that filter adds. A value no row has
	// gives an empty list, never not_found. Several sessions can share one principal and request id, and every match comes back.
	Match(ctx context.Context, filter AdmissionFilter) ([]Admission, error)
	// List returns the rows of session in sequence order, and only the queued, started and unknown ones when pending is set. A session
	// with no rows gives an empty list.
	List(ctx context.Context, session string, pending bool) ([]Admission, error)
	// Get returns the live row, else its retired copy, else nil.
	Get(ctx context.Context, admission string) (*Admission, error)
	// Latest returns the newest row of session by sequence number, of any status, whose payload has the top-level key marker, and nil
	// when none has. It stops at the first match.
	Latest(ctx context.Context, session, marker string) (*Admission, error)
	// SettledResult returns the row and its stored result, a retired copy included. Without fence: a missing row is not_found, and the
	// answer is nil unless the row is terminal with a stored result. With fence: the epoch fence; the row, not_found; a row with another
	// owner epoch or generation than fence is stale_generation; a row that is not terminal answers with a nil Result; a terminal row
	// without a stored result is storage_unavailable.
	SettledResult(ctx context.Context, admission string, fence *Fence) (*AdmissionResult, error)
	// RetiredReplay answers an input sent to a deleted session from its retired copies, and nil when the session is live. It runs
	// Input.Prepare, then one read: the epoch fence; nil for a live session; the retired copy of the exact identity, not_found when there
	// is none, the AdmittedConflict refusal when its digest differs, and the copy itself otherwise. It is a lookup and authorizes
	// nothing.
	RetiredReplay(ctx context.Context, in Input) (*Admission, error)
	// PendingTargets returns the distinct sessions that hold an admission in one of statuses, of principal when it is set. No statuses
	// match nothing.
	PendingTargets(ctx context.Context, statuses []AdmissionStatus, principal *Principal) (map[string]bool, error)
	// ListUnknown returns every unknown admission in sequence order, with its creation time, start time and attempts. The check that a
	// session is blocked and the listing of lost turns read it.
	ListUnknown(ctx context.Context) ([]Admission, error)
	// HasPending reports whether a row on one of sessions, any session when the list is empty, has one of statuses, any status when
	// statuses is nil. A list of statuses that is not nil and empty matches no row.
	HasPending(ctx context.Context, sessions []string, statuses []AdmissionStatus) (bool, error)
	// Busy reports whether session has a queued, started or unknown admission, or session or target has a registered, running or
	// unknown worker execution.
	Busy(ctx context.Context, session, target string) (bool, error)
	// WebhookPayloads returns the payloads of the signed webhook inputs for chat: native_text_v1.source names the chat on the webhook
	// platform and carries no automation, so a later completion on the same chat never counts.
	WebhookPayloads(ctx context.Context, chat string) ([]*jsonx.Object, error)
	// UnfinalizedWebhooks returns the ids of the terminal webhook inputs with a generation whose webhook session has not ended.
	UnfinalizedWebhooks(ctx context.Context) ([]string, error)
	// TerminalIDs returns the given ids that are terminal, live or retired.
	TerminalIDs(ctx context.Context, admissions []string) (map[string]bool, error)
	// CompactionCandidates returns, from one snapshot, the ids of the terminal API admissions that still carry an inline image beside
	// stored media, or a client history outside the Responses API.
	CompactionCandidates(ctx context.Context) ([]string, error)
	// HistoryMentions returns, from one snapshot, the highest message id in the store and the paths of refs that a message mentions by
	// their <sha256>/<name> tail, with either slash, as it is or escaped as JSON text.
	HistoryMentions(ctx context.Context, refs []*jsonx.Object) (int64, map[string]bool, error)
	// SettledMedia returns the attachments_v1 and native_text_v1 media lists of every terminal admission that has one, one list per row.
	SettledMedia(ctx context.Context) ([][]*jsonx.Object, error)
	// RetiredCandidates returns the key and the decoded value of every retirement candidate of kind, in key order.
	RetiredCandidates(ctx context.Context, kind CandidateKind) ([]RetiredCandidate, error)
}
