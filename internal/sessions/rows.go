package sessions

import (
	"context"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Rows provides row-level transcript mutations and queries. Writes to transcript rows fail with *Elsewhere when another live process
// owns the session. Turn-scoped writes (Replace, RewindTurn, RewritePruned) also fail with ErrNotOwned if unowned or
// *fault.CompressionClosed if ended by compression. Empty, reactions, and cooldown operations omit ownership guards.
type Rows interface {
	// Replace sets messages as the live transcript of id in one write and updates message/tool-call counts. ReplaceAll deletes all rows,
	// ReplaceLive deletes only active rows, and ReplaceArchive preserves matching leading active rows and marks trailing rows rewound.
	// With guard=true, fails on active foreign compression locks or turn leases while deleting expired locks and leases.
	Replace(ctx context.Context, id string, mode ReplaceMode, guard bool, messages []*sessionsv1.Message) error
	// Empty deletes all stored rows of id regardless of visibility and resets message and tool-call counts to zero without guards.
	Empty(ctx context.Context, id string) error
	// SetUserText updates the text of active user row message and optionally merges display metadata (nil deletes keys, preserving
	// concurrent keys like reactions) while clearing cached sent text so replay uses the new text. Returns false if not found.
	SetUserText(ctx context.Context, id string, message int64, text string, metadata map[string]any) (bool, error)
	// Deactivate marks row message as rewound, returning false if it does not belong to id.
	Deactivate(ctx context.Context, id string, message int64) (bool, error)
	// DeactivateKind marks all active rows in id with display kind display as rewound and returns the count changed.
	DeactivateKind(ctx context.Context, id, display string) (int, error)
	// Restamp updates display kind and replaces display metadata (nil clears it) on the newest active row matching role and text.
	Restamp(ctx context.Context, id string, role sessionsv1.Role, text, display string, metadata map[string]any) (bool, error)
	// ActiveIDs returns active row IDs for id in ascending order.
	ActiveIDs(ctx context.Context, id string) ([]int64, error)
	// Watermark returns the highest active row ID in id, or 0 if none exist.
	Watermark(ctx context.Context, id string) (int64, error)
	// Live returns message if still active, otherwise its unique active compaction copy (matching UID and role), or 0 if neither exists.
	Live(ctx context.Context, id string, message int64) (int64, error)
	// LatestRow returns the newest active user/assistant row ID offset rows back (optionally requiring non-empty text), or 0.
	LatestRow(ctx context.Context, id string, role sessionsv1.Role, offset int, text bool) (int64, error)
	// LastRole returns the newest active non-system row's role in id, or ROLE_UNSPECIFIED if none exist.
	LastRole(ctx context.Context, id string) (sessionsv1.Role, error)
	// RoleOf returns the role of active row message in id, or ROLE_UNSPECIFIED if inactive or missing.
	RoleOf(ctx context.Context, id string, message int64) (sessionsv1.Role, error)
	// HasPlatformID reports whether any row in id (of any visibility) contains platform in its newline-delimited platform message IDs.
	HasPlatformID(ctx context.Context, id, platform string) (bool, error)
	// PullRequests returns tool rows across ids containing "/pull/", ordered oldest first.
	PullRequests(ctx context.Context, ids []string) ([]PullHit, error)
	// PlanRewind validates and plans RewindTurn without writing (negative ordinal counts backward from the newest user turn).
	PlanRewind(ctx context.Context, id string, ordinal int, ask RewindAsk) (RewindPlan, error)
	// RewindTurn rewinds the user turn at ordinal and all subsequent active rows atomically, preserving any summary-carrier handoff
	// scaffold as the new head and verifying planned active IDs and target text did not change.
	RewindTurn(ctx context.Context, id string, ordinal int, ask RewindAsk) (TurnRewind, error)
	// React toggles, sets, or removes author's reaction on a visible row in id's resume lineage without modifying row revision.
	React(ctx context.Context, id string, message int64, emoji, author string) ([]*sessionsv1.Reaction, bool, error)
	// UnseenReactions returns unannounced reactions for author on visible rows in id's resume lineage in row order and marks them seen.
	UnseenReactions(ctx context.Context, id, author string) ([]*sessionsv1.Reacted, error)
	// ConversationGeneration returns the number of reset boundaries crossed by (source, key), or 0 if never reset or missing.
	ConversationGeneration(ctx context.Context, source, key string) (int64, error)
	// Conversation returns transcript rows for view in replay order (across resume lineage root-first if lineage is true), stripping
	// echoed memory recall blocks and surrounding whitespace from user/assistant messages.
	Conversation(ctx context.Context, id string, view View, lineage bool) ([]*sessionsv1.Message, error)
	// Resume reads both model-facing active rows (with consecutive user rows merged) and display-view lineage messages in one transaction.
	Resume(ctx context.Context, id string) (model, display []*sessionsv1.Message, err error)
	// ConversationMark returns a fingerprint over the session (or its resume lineage) covering active counts, max ID, and revisions.
	ConversationMark(ctx context.Context, id string, lineage bool) (ConversationMark, error)
	// ResumeSize counts messages loaded on resume (up to limit+1) across lineage or tip only, returning *ResumeTooLarge if exceeded.
	ResumeSize(ctx context.Context, id string, limit int64, tip bool) (int64, error)
	// RewritePruned atomically updates pruned rows in place (archiving original bodies as twins with display slots, marking rewritten rows
	// model-only) and merges patch into model_config. Fails with fault.PruneRowUnresolved or fault.PruneRowStale on mismatch.
	RewritePruned(ctx context.Context, id string, changes []PrunedChange, patch map[string]any) (int, error)
	// Rewritten returns row IDs from held that no longer match their active database rows in content or version.
	Rewritten(ctx context.Context, id string, held []*sessionsv1.Message) ([]int64, error)
	// ShedCarriers atomically transforms or removes metadata under key on active assistant rows below before using shed, enforcing
	// ownership and ErrNotFound guards. Returns modified row count.
	ShedCarriers(ctx context.Context, id string, before int64, key string, shed func(carrier []byte) ([]byte, bool)) (int, error)
	// RecordCooldown extends the compression cooldown deadline to max(stored, until) and sets failure text, logging store errors.
	RecordCooldown(ctx context.Context, id string, until time.Time, failure string)
	// ClearCooldown clears the compression cooldown deadline and failure text while preserving other counters, logging store errors.
	ClearCooldown(ctx context.Context, id string)
	// ActiveCooldown returns the active compression cooldown deadline and failure text at at (zero until if inactive).
	ActiveCooldown(ctx context.Context, id string, at time.Time) (until time.Time, failure string, err error)
	// CooldownSnapshot returns the stored compression cooldown deadline and failure text without filtering by time.
	CooldownSnapshot(ctx context.Context, id string) (CooldownSnapshot, error)
	// RestoreCooldown atomically restores snapshot and verifies the stored state matches, failing with fault.CooldownRestoreRefused on
	// mismatch (missing sessions are ignored).
	RestoreCooldown(ctx context.Context, id string, snapshot CooldownSnapshot) error
}

// QueuedPromptKey marks user rows stored while queued behind a running turn. Lifecycle.RetireQueued and Records.Reopen exclude them from
// model context if never executed.
const QueuedPromptKey = "_queued_prompt"

// Detached handles out-of-band message appends and sent-text updates.
type Detached interface {
	// AppendBatch appends messages in one transaction (or chunks of size chunk when > 0), repairing or adopting rows referenced by ID or
	// UID+Version and pre-assigning UIDs across the entire batch. Returns *BatchError on partial failure.
	AppendBatch(ctx context.Context, id string, chunk int, messages []*sessionsv1.Message) ([]Outcome, error)
	// AppendOnce inserts a user row once per unique key across id's compression lineage, returning its row ID and whether it was inserted.
	// Rejects new inserts with fault.TurnLeaseLost if a turn is active or *fault.CompressionClosed if compression-ended.
	AppendOnce(ctx context.Context, id, key string, message *sessionsv1.Message) (int64, bool, error)
	// SetSent records sent as the model-facing text for active user row message when its text equals text.
	SetSent(ctx context.Context, id string, message int64, text, sent string) (bool, error)
	// SetLatestSent records sent on the newest active user row in id when its text equals text (prefer SetSent when the row ID is known).
	SetLatestSent(ctx context.Context, id, text, sent string) (bool, error)
}

// Probes provides narrow read-only inspection queries for guards, sweeps, and suggestions.
type Probes interface {
	// LatestDialogue returns the stored text of the newest non-blank active user or assistant row in id, or false if none exists.
	LatestDialogue(ctx context.Context, id string) (string, bool, error)
	// StorageState returns the session ID, visibility state, and superseded flag for row message, or false if missing.
	StorageState(ctx context.Context, message int64) (StorageState, bool, error)
	// Accepted reports whether an unobserved active or folded user row in id was appended by admission.
	Accepted(ctx context.Context, id, admission string) (bool, error)
	// AcceptedRow returns the newest unobserved active user row ID appended by admission in id, or 0 if none exists.
	AcceptedRow(ctx context.Context, id, admission string) (int64, error)
	// Nearby returns up to window adjacent rows (regardless of visibility) on each side of message in id.
	Nearby(ctx context.Context, id string, message int64, window int) (Window, error)
	// LatestResult returns the newest paired result for tool in id's shown lineage up to max characters accepted by valid.
	LatestResult(ctx context.Context, id, tool string, max int, valid func(text string) bool) (string, bool, error)
	// CallsNaming streams assistant tool calls since since containing word (case-insensitive) until each returns an error.
	CallsNaming(ctx context.Context, since time.Time, word string, each func(session, calls string) error) error
	// ResultsHolding streams tool rows since since containing any word in words (case-insensitive) until each returns an error.
	ResultsHolding(ctx context.Context, since time.Time, words []string, each func(session, call, tool, text string) error) error
	// HasMessages reports whether the store contains any transcript rows.
	HasMessages(ctx context.Context) (bool, error)
	// OneRead executes read against a consistent store snapshot (a single read transaction when supported, or checking for concurrent
	// writes), returning whether reads were consistent and pinned to a single transaction.
	OneRead(ctx context.Context, read func(ctx context.Context) error) (consistent, pinned bool, err error)
}

// ReplaceMode selects how Replace handles existing transcript rows.
type ReplaceMode int

const (
	// ReplaceAll deletes all stored rows before inserting replacements.
	ReplaceAll ReplaceMode = iota
	// ReplaceLive deletes only active rows, preserving compaction-folded rows.
	ReplaceLive
	// ReplaceArchive keeps matching leading active rows in place and marks remaining active rows rewound.
	ReplaceArchive
)

// ErrRewindTarget indicates that a rewindable user turn does not exist at the requested ordinal. Field and Detail are single printable
// lines within the fault.Refuse limits, so the literal holds exactly the values fault.Refuse would build.
var ErrRewindTarget = &fault.Refusal{Reason: fault.ReasonInvalidParams, Field: "turn",
	Detail: "No user turn in active messages at that position, so nothing was rewound."}

// RewindAsk configures a user-turn rewind operation.
type RewindAsk struct {
	Warm      []*sessionsv1.Message
	Retryable bool
	Composite bool
	Adopt     bool
}

// RewindPlan contains the pre-write state and resolved targets for a user-turn rewind.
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

// TurnRewind summarizes the applied rewind: resulting prefix, rewound prompt, rewound row count, and undone turn count.
type TurnRewind struct {
	Prefix   []*sessionsv1.Message
	Live     *sessionsv1.Message
	LiveText string
	Rewound  int
	Undone   int
}

// PullHit represents a tool row referencing a pull request.
type PullHit struct {
	Session, Text string
}

// ConversationMark fingerprints the replayable state of a session or lineage.
type ConversationMark struct {
	Lineage                []string
	Active, Last, Revision int64
}

// PrunedChange describes an in-place row edit performed by tool-result pruning.
type PrunedChange struct {
	Original, Before, Replacement *sessionsv1.Message
}

// CooldownSnapshot preserves stored compression cooldown state for rollback on cancellation.
type CooldownSnapshot struct {
	Present bool
	Until   time.Time
	Error   string
}

// Check rejects cooldown snapshots for missing sessions that specify a deadline or error.
func (c CooldownSnapshot) Check() error {
	if !c.Present && (!c.Until.IsZero() || c.Error != "") {
		return fault.Refuse(fault.ReasonInvalidParams, "cooldown", "A cooldown snapshot for a nonexistent session cannot carry a deadline or error.")
	}
	return nil
}

// Disposition indicates how AppendBatch handled a message.
type Disposition int

const (
	// BatchAppended indicates the message was inserted as a new row.
	BatchAppended Disposition = iota
	// BatchRepaired indicates the message matched or repaired an existing row.
	BatchRepaired
	// BatchAdopted indicates another writer modified the row and the stored row was adopted.
	BatchAdopted
)

// Outcome reports the row ID, disposition, version, and optional canonical fields adopted from storage during AppendBatch.
type Outcome struct {
	ID          int64
	Disposition Disposition
	Version     string
	Canonical   *sessionsv1.Message
}

// BatchError reports an AppendBatch failure along with outcomes from already-committed chunks.
type BatchError struct {
	Done []Outcome
	Err  error
}

func (e *BatchError) Error() string { return e.Err.Error() }

// Unwrap returns the underlying error that halted the batch.
func (e *BatchError) Unwrap() error { return e.Err }

// onceKeys escapes '%' and ':' to prevent key collisions in AppendOnce keys.
var onceKeys = strings.NewReplacer("%", "%25", ":", "%3A")

// DeliveryKey builds the AppendOnce deduplication key for a background delegation result.
func DeliveryKey(delegation, notice string) (string, error) {
	if delegation == "" {
		return "", fault.Refuse(fault.ReasonInvalidParams, "delegation_id", "A delegation result requires a delegation_id to ensure single delivery.")
	}
	return "delegation:" + onceKeys.Replace(delegation) + ":" + notice, nil
}

// CompletionKey builds the AppendOnce deduplication key for an unobserved input completion notice.
func CompletionKey(admission string) (string, error) {
	if admission == "" {
		return "", fault.Refuse(fault.ReasonInvalidParams, "admission", "A completion note requires an admission ID to ensure single delivery.")
	}
	return "completion:" + admission, nil
}

// RowState classifies a transcript row's lifecycle state.
type RowState int

const (
	// RowActive indicates the row is live and sent to the model.
	RowActive RowState = iota
	// RowArchived indicates the row was folded by compaction (still displayed, excluded from model context).
	RowArchived
	// RowRewound indicates the row was rewound or deleted.
	RowRewound
)

// StorageState reports the session, lifecycle state, and superseded status of a transcript row.
type StorageState struct {
	Session    string
	State      RowState
	Superseded bool
}
