package sessions

import (
	"context"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Rows edits and inspects the stored rows of a transcript one verb at a time. A write that changes transcript rows refuses with
// *Elsewhere while another live process runs the session, the guard that stands for a turn lease here (it has the kind
// fault.ErrTurnLeaseLost). The writes a turn makes, Replace, RewindTurn and RewritePruned, also refuse with ErrNotOwned when this process
// does not run the session, and Replace, RewindTurn and RewritePruned refuse with *fault.CompressionClosed, carrying the continuation,
// when a summary ended the session. Empty, the reaction verbs and the compression wait verbs take no ownership guard: a chat app reacts to
// a session a terminal runs, and a wait or a reaction is not a transcript row. Reads never write.
type Rows interface {
	// Replace makes messages the live transcript of the session in one write, and sets its message and tool call counts to the rows
	// left live. ReplaceAll deletes every stored row first, ReplaceLive deletes only the active rows, and ReplaceArchive keeps in place
	// the leading active rows that messages repeats (same role, call id, text and tool calls) and marks the rest of the active rows
	// rewound instead of deleting them. Each message gets its stored id, time, uid and version. With guard, another holder's live
	// compression lock refuses with fault.CompressionInProgress and a live turn lease with fault.TurnLeaseLost, and an expired lock or
	// lease is removed. A row that can't be stored changes nothing.
	Replace(ctx context.Context, id string, mode ReplaceMode, guard bool, messages []*sessionsv1.Message) error
	// Empty deletes every stored row of the session, whatever its visibility, and sets its message and tool call counts to zero in one
	// write. No guard applies, so a session a summary ended is emptied too, and a session the store does not have is left as it is.
	Empty(ctx context.Context, id string) error
	// SetUserText rewrites the text of one active user row of the session and returns false when it has no such row. With metadata the
	// same write merges metadata into the row's display metadata (its keys win, a nil value removes the key, keys another writer added
	// such as reactions stay) and clears the text sent to the model, so the next replay sends the new text.
	SetUserText(ctx context.Context, id string, message int64, text string, metadata map[string]any) (bool, error)
	// Deactivate marks one row of the session rewound, and leaves a row that is already inactive as it is. It returns false for a row
	// outside the session.
	Deactivate(ctx context.Context, id string, message int64) (bool, error)
	// DeactivateKind marks every active row of the session with the display kind rewound and returns how many it changed.
	DeactivateKind(ctx context.Context, id, display string) (int, error)
	// Restamp sets the display kind and replaces the display metadata (nil clears it) of the newest active row with the role and exactly
	// the text. It returns false when no row matches or when id, text or display is empty.
	Restamp(ctx context.Context, id string, role sessionsv1.Role, text, display string, metadata map[string]any) (bool, error)
	// ActiveIDs returns the ids of the active rows of the session in order.
	ActiveIDs(ctx context.Context, id string) ([]int64, error)
	// Watermark returns the highest id of an active row of the session, 0 when it has none.
	Watermark(ctx context.Context, id string) (int64, error)
	// Live returns the row itself while it is active, else the single active copy of it that a compaction made (same uid and role), else
	// 0, also when the row belongs to another session or more than one copy is active.
	Live(ctx context.Context, id string, message int64) (int64, error)
	// LatestRow returns the id of the newest active row with the role, offset rows back, skipping rows without text when text is true.
	// It returns 0 when there is none, when the role is not user or assistant, or when offset is negative.
	LatestRow(ctx context.Context, id string, role sessionsv1.Role, offset int, text bool) (int64, error)
	// LastRole returns the role of the newest active row that is not a system row, ROLE_UNSPECIFIED when there is none.
	LastRole(ctx context.Context, id string) (sessionsv1.Role, error)
	// RoleOf returns the role of the row while it is active and in the session, ROLE_UNSPECIFIED otherwise.
	RoleOf(ctx context.Context, id string, message int64) (sessionsv1.Role, error)
	// HasPlatformID reports whether any row of the session, of any visibility, carries the message id the platform gave it, matched
	// against each line of an id that holds several.
	HasPlatformID(ctx context.Context, id, platform string) (bool, error)
	// PullRequests returns the tool rows of the sessions whose text holds /pull/, oldest first. Empty ids are left out.
	PullRequests(ctx context.Context, ids []string) ([]PullHit, error)
	// PlanRewind makes every read and check of RewindTurn and writes nothing. A negative ordinal counts user turns back from the newest.
	// It fails with ErrRewindTarget when no rewindable user turn is at the ordinal, with *fault.RewindRefused when ask.Warm disagrees
	// with the stored history or the target has no stored identity, and with an invalid_params refusal when ask.Retryable is set and the
	// turn can't be sent again.
	PlanRewind(ctx context.Context, id string, ordinal int, ask RewindAsk) (RewindPlan, error)
	// RewindTurn rewinds the user turn at the ordinal and every later active row, keeping the handoff scaffold of a summary carrier as
	// the new head. It runs the checks of PlanRewind and then one write that holds the planned active ids and target text, failing with
	// *fault.RewindRefused when either changed. The rewind count of the session moves.
	RewindTurn(ctx context.Context, id string, ordinal int, ask RewindAsk) (TurnRewind, error)
	// React sets, replaces or clears the author's one reaction on a row that a resume of the session shows (an active or folded row of
	// any segment of its resume lineage). The same emoji again, or an empty emoji, clears it. It returns the row's reactions after the
	// write and true, or nil and false with nothing written for any other row. A reaction never changes the row or its revision.
	React(ctx context.Context, id string, message int64, emoji, author string) ([]*sessionsv1.Reaction, bool, error)
	// UnseenReactions returns the author's reactions that were not announced yet, on the active and folded rows of the session's resume
	// lineage in row order, and marks them seen in the same write.
	UnseenReactions(ctx context.Context, id, author string) ([]*sessionsv1.Reacted, error)
	// ConversationGeneration returns how many reset boundaries the chat with the source and session key crossed, 0 when it never reset
	// or when either part is empty.
	ConversationGeneration(ctx context.Context, source, key string) (int64, error)
	// Conversation returns the rows of the view in replay order: the session's own, or with lineage its resume lineage root first. The
	// display view returns each shown message once across the segments, and leaves out a message whose newest row was removed. A user or
	// assistant message reads without recalled memory a model echoed into it and without the spaces around its text.
	Conversation(ctx context.Context, id string, view View, lineage bool) ([]*sessionsv1.Message, error)
	// Resume returns both resume reads from one read transaction: model holds the active rows of the session with their role order mended
	// the way the model reads them (two user rows in a row read as one message), and display the shown messages of its resume lineage.
	// The display equals its own Conversation read, and so does the model when its rows need no mending.
	Resume(ctx context.Context, id string) (model, display []*sessionsv1.Message, err error)
	// ConversationMark returns the fingerprint of what a replay of the session, or with lineage of its resume lineage, would read. An
	// append, rewind, compaction, edit in place or reaction changes it.
	ConversationMark(ctx context.Context, id string, lineage bool) (ConversationMark, error)
	// ResumeSize counts the rows a resume would load, the shown messages of the lineage or with tip the active rows of the session, up
	// to limit + 1, and fails with *ResumeTooLarge above limit. A limit of 0 returns 0 without counting, and a negative limit fails with
	// an invalid_params refusal.
	ResumeSize(ctx context.Context, id string, limit int64, tip bool) (int64, error)
	// RewritePruned rewrites each pruned row in place and merges patch into the session's model config, in one write. Only the columns
	// where Replacement differs from Before, with Original's text and tool calls over it where Original carries them, are written, and a
	// change without one writes nothing. Each rewritten row leaves an archived twin with its old body and its slot, keeps its id and place
	// for the model, and becomes model-only, and its Replacement gets the new version. A row that can't be named exactly fails with
	// fault.PruneRowUnresolved, and one another writer changed with fault.PruneRowStale, both before anything is written. It returns how
	// many rows it rewrote.
	RewritePruned(ctx context.Context, id string, changes []PrunedChange, patch map[string]any) (int, error)
	// Rewritten returns the ids of held messages whose active row no longer holds what the message holds, the compare a compaction runs
	// in its write. A message names its row by Id, else by Uid with Version. Absent and inactive rows are not reported.
	Rewritten(ctx context.Context, id string, held []*sessionsv1.Message) ([]int64, error)
	// ShedCarriers rewrites, in one write, the carrier kept under key on each active assistant row of the session whose id is below before:
	// shed returns the carrier without what a newer reply makes dead weight and whether it changed, and a row it leaves alone is not
	// written. A carrier left with nothing is removed from its row. It returns how many rows it rewrote, writes nothing for an empty id or
	// key, a before below 1 or no shed, and refuses with *Elsewhere while another live process runs the session and with ErrNotFound for
	// a session the store does not have.
	ShedCarriers(ctx context.Context, id string, before int64, key string, shed func(carrier []byte) ([]byte, bool)) (int, error)
	// RecordCooldown holds compression off after a failure: the deadline keeps the later of the stored and the given one, and the
	// failure text replaces the stored one. A store failure is logged and never returned.
	RecordCooldown(ctx context.Context, id string, until time.Time, failure string)
	// ClearCooldown clears the compression deadline and failure text and keeps the session's other counters. A store failure is logged
	// and never returned.
	ClearCooldown(ctx context.Context, id string)
	// ActiveCooldown returns the compression deadline still running at at, and its failure text. A zero until means none runs.
	ActiveCooldown(ctx context.Context, id string, at time.Time) (until time.Time, failure string, err error)
	// CooldownSnapshot returns the stored compression deadline and failure text without filtering by time. A session the store does not
	// have reads a snapshot that is not present.
	CooldownSnapshot(ctx context.Context, id string) (CooldownSnapshot, error)
	// RestoreCooldown writes the snapshot back exactly and reads it again. A snapshot that fails Check fails with its refusal. An absent
	// snapshot over a session that exists now, or a read back that differs, fails with fault.CooldownRestoreRefused. A session that is
	// gone is not an error.
	RestoreCooldown(ctx context.Context, id string, snapshot CooldownSnapshot) error
}

// QueuedPromptKey is the display metadata key, holding true, that marks a user row stored while its prompt waited behind a running turn.
// The turn that takes the prompt up stores its own row without the key, so a row that still holds the key was never run, and
// Lifecycle.RetireQueued and Records.Reopen take it out of the model's view.
const QueuedPromptKey = "_queued_prompt"

// Detached stores results that arrive between turns, and rows the caller already holds.
type Detached interface {
	// AppendBatch stores the messages at the end of the session in one write, or in one write per chunk rows when chunk is positive and
	// smaller than the batch. A message that names a stored row, by Id or by Uid with Version, repairs or adopts that row instead of
	// storing a copy: a blank assistant row takes the message's text, a row another writer changed is adopted as it is stored, and a
	// message marked Restored that replays an active row as stored is not inserted. The store gives every message and tool call its uid
	// over the whole batch before the first chunk, so a result pairs with its call across a chunk boundary. It returns one outcome per
	// message in order, and an empty batch writes nothing. A failure is a *BatchError holding the outcomes of the chunks that committed.
	AppendBatch(ctx context.Context, id string, chunk int, messages []*sessionsv1.Message) ([]Outcome, error)
	// AppendOnce stores the message as a user row once per key over the compression lineage of the session (the session and every
	// earlier segment, rewound rows included) and returns its id and whether it stored it now. A row with the key returns its id with
	// no other check, also under a running turn and in a session a summary ended. A new row refuses with fault.TurnLeaseLost while a
	// turn of the session runs, and with *fault.CompressionClosed when a summary ended the session. An empty key fails with an
	// invalid_params refusal.
	AppendOnce(ctx context.Context, id, key string, message *sessionsv1.Message) (int64, bool, error)
	// SetSent stores sent as the text the model receives for one active user row of the session whose text is text, and returns false
	// when no such row matches.
	SetSent(ctx context.Context, id string, message int64, text, sent string) (bool, error)
	// SetLatestSent stores sent as the text the model receives for the newest active user row of the session when its text is text. It
	// is safe only when the caller knows that row is the message it sent, and SetSent names the row.
	SetLatestSent(ctx context.Context, id, text, sent string) (bool, error)
}

// Probes answers the narrow questions that guards, sweeps and suggestions ask of the transcripts.
type Probes interface {
	// LatestDialogue returns the stored text of the newest active user or assistant row whose text is not blank, and false when there is
	// none.
	LatestDialogue(ctx context.Context, id string) (string, bool, error)
	// StorageState returns the session, the state and whether a compaction replaced it with a rewritten copy, of the row message, and
	// false when no row has the id.
	StorageState(ctx context.Context, message int64) (StorageState, bool, error)
	// Accepted reports whether an unobserved active or folded user row of the session was appended by the turn of the admission.
	Accepted(ctx context.Context, id, admission string) (bool, error)
	// AcceptedRow returns the id of the newest unobserved active user row of the session that the turn of the admission appended, 0 when
	// there is none.
	AcceptedRow(ctx context.Context, id, admission string) (int64, error)
	// Nearby returns up to window rows of every visibility on each side of the message, and an empty window when the message is not in
	// the session.
	Nearby(ctx context.Context, id string, message int64, window int) (Window, error)
	// LatestResult returns the newest result of the tool, paired with a call of that tool, in the shown lineage of the session that has
	// at most max characters and that valid accepts. A result one of whose copies a later row of the lineage removed is skipped, as a
	// display read hides it.
	LatestResult(ctx context.Context, id, tool string, max int, valid func(text string) bool) (string, bool, error)
	// CallsNaming calls each with the session and the stored tool calls of every assistant row since the time whose tool calls hold word
	// in any ASCII case, inside one read that ends when each returns an error.
	CallsNaming(ctx context.Context, since time.Time, word string, each func(session, calls string) error) error
	// ResultsHolding calls each with the session, call id, tool name and text of every tool row with a call id since the time whose text
	// holds one of words in any ASCII case, in no set order, inside one read that ends when each returns an error.
	ResultsHolding(ctx context.Context, since time.Time, words []string, each func(session, call, tool, text string) error) error
	// HasMessages reports whether the store holds any transcript row.
	HasMessages(ctx context.Context) (bool, error)
	// OneRead runs read so that every store read made through the context it gets sees one state of the store. Pinned is true when the
	// reads ran in one read transaction, reused by a nested OneRead, and consistent is then false when that transaction ended before read
	// did. Pinned is false when the store can't hold one without keeping its writes waiting: each read is then its own, and consistent is
	// false once any write landed while read ran. Either way a false consistent means the caller reads again. A nested OneRead answers the
	// pinned of the one around it. No lock is held across read, and a write made inside it never waits for it.
	OneRead(ctx context.Context, read func(ctx context.Context) error) (consistent, pinned bool, err error)
}

// ReplaceMode is how Replace treats the rows it replaces.
type ReplaceMode int

const (
	// Every stored row is deleted first
	ReplaceAll ReplaceMode = iota
	// Only the active rows are deleted, and rows a compaction folded stay
	ReplaceLive
	// The leading active rows that the replacement repeats stay in place, and the rest of the active rows are marked rewound
	ReplaceArchive
)

// ErrRewindTarget refuses a rewind when no rewindable user turn is at the place asked for: the transcript has no user turn, the place is
// past the newest one, the row is not a turn the user started, or the caller asked for a summary carrier and the turn is a plain one.
var ErrRewindTarget = fault.Refuse(fault.ReasonInvalidParams, "turn", "No user turn of the active messages is at that place, so nothing was rewound.")

// RewindAsk shapes a user turn rewind. Warm is the history the caller holds, which must agree with the stored one when set. Retryable
// asks for a turn that can be sent again and Composite for a summary carrier. Adopt stamps the installed history with stored row ids.
type RewindAsk struct {
	Warm      []*sessionsv1.Message
	Retryable bool
	Composite bool
	Adopt     bool
}

// RewindPlan is every read and check of a user turn rewind without the write. Target is the row of the turn, and Active and Text are the
// active ids and the target text the write holds. Scaffold is the handoff scaffold of a summary carrier, nil for a plain turn. Prefix
// is the history to install (warm when the ask had one) and Durable the stored history before the turn. Live is the rewound turn as the
// user sent it and LiveText its text. Users holds the places of the stored user turns, and Ordinal is the turn resolved from the ordinal
// asked for.
type RewindPlan struct {
	Target   int64
	Active   []int64
	Text     string
	Scaffold *sessionsv1.Message
	Prefix   []*sessionsv1.Message
	Durable  []*sessionsv1.Message
	Live     *sessionsv1.Message
	LiveText string
	Users    []int
	Ordinal  int
}

// TurnRewind is what a user turn rewind did: the history to install, the rewound turn as the user sent it and its text, the rows it
// marked rewound and the user turns it undid.
type TurnRewind struct {
	Prefix   []*sessionsv1.Message
	Live     *sessionsv1.Message
	LiveText string
	Rewound  int
	Undone   int
}

// PullHit is a tool row whose text mentions a pull request: the session that stores it and its text.
type PullHit struct {
	Session, Text string
}

// ConversationMark is a fingerprint of what a replay read loads: the segments read, root first, the count and highest id of their
// active rows, and the sum of their revisions.
type ConversationMark struct {
	Lineage                []string
	Active, Last, Revision int64
}

// PrunedChange is one row a prune edited. Original is the held message that names the stored row and that the compare checks, by its Id
// or else by its Uid with Version. Before is the message as it was written before the prune, and Replacement the message after it: the
// columns Replacement changes from Before are the ones written. Where Original and Before both carry a field, the store names, compares
// and diffs the row by Original's.
type PrunedChange struct {
	Original, Before, Replacement *sessionsv1.Message
}

// CooldownSnapshot is the stored compression deadline and failure text without filtering by time, kept so a cancelled compression can
// put them back. Present tells whether the session existed. A zero Until stores no deadline.
type CooldownSnapshot struct {
	Present bool
	Until   time.Time
	Error   string
}

// Check refuses a snapshot of a session that did not exist but that carries a deadline or failure text.
func (c CooldownSnapshot) Check() error {
	if !c.Present && (!c.Until.IsZero() || c.Error != "") {
		return fault.Refuse(fault.ReasonInvalidParams, "cooldown", "A compression wait of a session that did not exist can't carry a deadline or a failure.")
	}
	return nil
}

// Disposition is what a batch append did with one message.
type Disposition int

const (
	// The message was stored as a new row
	BatchAppended Disposition = iota
	// The message rewrote the row it names, or matched it as it is stored
	BatchRepaired
	// The row the message names was changed by another writer, and the stored row stands for the message
	BatchAdopted
)

// Outcome is what a batch append did with one message: the row that holds it, the disposition, the row's version, and in Canonical
// the part of the stored row the caller takes in place of what it sent. A BatchAdopted message whose version the row no longer has
// gets the whole row as stored, Version set. A BatchAdopted message without a version that named a reply another writer filled gets
// the stored text alone, in Text with nothing else set, and keeps its other fields. A BatchRepaired message that lacked the display
// kind, the refusal notice, the data use, the typed text of a withheld message, the reasoning tokens, the unread excerpt mark, the
// commentary or the category the row holds gets those alone, in Display, Refused, DataUse, Withheld, ReasoningTokens, UnreadExcerpt,
// Commentary and Category. Canonical is nil when nothing was lent.
type Outcome struct {
	ID          int64
	Disposition Disposition
	Version     string
	Canonical   *sessionsv1.Message
}

// BatchError is a batch append that failed after some of its chunks committed. Done holds the outcomes of the messages those chunks
// stored, in batch order, so the caller marks them stored and a retry of the batch repairs them instead of storing them again.
type BatchError struct {
	Done []Outcome
	Err  error
}

func (e *BatchError) Error() string { return e.Err.Error() }

// Unwrap returns the failure that stopped the batch.
func (e *BatchError) Unwrap() error { return e.Err }

// onceKeys escapes the parts of a once key so that no two parts read as the same key
var onceKeys = strings.NewReplacer("%", "%25", ":", "%3A")

// DeliveryKey returns the once key of a background delegation result: delegation:<delegation id>:<notice>. The key is the event's unit
// id and its notice, never its text or display kind, so a replay with other text finds the first row. An empty delegation id fails with
// an invalid_params refusal.
func DeliveryKey(delegation, notice string) (string, error) {
	if delegation == "" {
		return "", fault.Refuse(fault.ReasonInvalidParams, "delegation_id", "A delegation result needs its delegation id, so it is stored once.")
	}
	return "delegation:" + onceKeys.Replace(delegation) + ":" + notice, nil
}

// CompletionKey returns the once key of the note that reports a finished input nobody watched: completion:<admission id>. An empty
// admission id fails with an invalid_params refusal.
func CompletionKey(admission string) (string, error) {
	if admission == "" {
		return "", fault.Refuse(fault.ReasonInvalidParams, "admission", "A completion note needs the id of its input, so it is stored once.")
	}
	return "completion:" + admission, nil
}

// RowState is whether a row is active, folded by a compaction or rewound.
type RowState int

const (
	// The row is live: the model receives it
	RowActive RowState = iota
	// A compaction folded the row: it stays shown but the model no longer receives it
	RowArchived
	// The row was rewound or removed
	RowRewound
)

// StorageState is where a row is stored and in what state. Superseded tells that the row was rewound after a compaction stored a
// rewritten copy of its message (same uid, other text).
type StorageState struct {
	Session    string
	State      RowState
	Superseded bool
}
